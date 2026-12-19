package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/minio/minio-go/v7/pkg/s3utils"
)

// s3Config is one S3-compatible storage added on the settings page.
// SecretKey never leaves the server.
type s3Config struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Endpoint   string `json:"endpoint"`
	Region     string `json:"region"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	AccessKey  string `json:"accessKey"`
	SecretKey  string `json:"-"`
	Addressing string `json:"addressing"`
	ListV1     bool   `json:"listV1"`
	// DirectOriginal sends browsers to a short-lived presigned URL for the
	// original instead of streaming it through this process. PublicEndpoint is
	// the address browsers can reach; empty means the same as Endpoint.
	DirectOriginal bool   `json:"directOriginal"`
	PublicEndpoint string `json:"publicEndpoint"`
}

const (
	addressingAuto    = "auto"
	addressingPath    = "path"
	addressingVirtual = "virtual"
)

var errStorageNotFound = errors.New("storage not found")

// userError is a validation message safe to show on the settings page.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &userError{msg: fmt.Sprintf(format, args...)}
}

// normalize trims input and fills defaults. An endpoint without a scheme uses
// HTTPS; an empty region is detected from the service when first used.
func (c s3Config) normalize() (s3Config, error) {
	c.Name = strings.TrimSpace(c.Name)
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	c.Region = strings.TrimSpace(c.Region)
	c.Bucket = strings.TrimSpace(c.Bucket)
	c.AccessKey = strings.TrimSpace(c.AccessKey)
	c.SecretKey = strings.TrimSpace(c.SecretKey)
	c.Addressing = strings.TrimSpace(c.Addressing)
	c.PublicEndpoint = strings.TrimSpace(c.PublicEndpoint)

	endpoint, err := normalizeEndpoint(c.Endpoint)
	if err != nil {
		return c, err
	}
	c.Endpoint = endpoint
	if c.PublicEndpoint != "" {
		public, err := normalizeEndpoint(c.PublicEndpoint)
		if err != nil {
			return c, invalid("浏览器访问地址格式不正确，例如 https://s3.example.com")
		}
		c.PublicEndpoint = public
	}
	if c.Bucket == "" {
		return c, invalid("请填写 Bucket")
	}
	if err := s3utils.CheckValidBucketName(c.Bucket); err != nil {
		return c, invalid("Bucket 名称不合法：%s", c.Bucket)
	}
	prefix, err := cleanObjectPrefix(c.Prefix)
	if err != nil {
		return c, invalid("前缀不能包含 .. 或多余的斜杠")
	}
	c.Prefix = strings.TrimSuffix(prefix, "/")
	if strings.ContainsAny(c.Region, " /\\") {
		return c, invalid("Region 格式不正确")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return c, invalid("请填写 Access Key 和 Secret Key")
	}
	switch c.Addressing {
	case "":
		c.Addressing = addressingAuto
	case addressingAuto, addressingPath, addressingVirtual:
	default:
		return c, invalid("寻址方式只能是自动、路径或虚拟主机")
	}
	if c.Name == "" {
		c.Name = c.Bucket
	}
	if utf8.RuneCountInString(c.Name) > 40 {
		return c, invalid("名称最多 40 个字")
	}
	return c, nil
}

func normalizeEndpoint(raw string) (string, error) {
	if raw == "" {
		return "", invalid("请填写 Endpoint")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", invalid("Endpoint 格式不正确，例如 https://s3.example.com")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", invalid("Endpoint 只能使用 http:// 或 https://")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", invalid("Endpoint 只填协议、域名和端口，bucket 和路径分别填写在下面")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (s *store) migrateStorages() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS storages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  region TEXT NOT NULL DEFAULT '',
  bucket TEXT NOT NULL,
  prefix TEXT NOT NULL DEFAULT '',
  access_key TEXT NOT NULL,
  secret_key TEXT NOT NULL,
  addressing TEXT NOT NULL DEFAULT 'auto',
  list_v1 INTEGER NOT NULL DEFAULT 0
)`)
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, def string }{
		{"direct_original", "INTEGER NOT NULL DEFAULT 0"},
		{"public_endpoint", "TEXT NOT NULL DEFAULT ''"},
	} {
		has, err := s.hasColumn("storages", col.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := s.db.Exec(`ALTER TABLE storages ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				return err
			}
		}
	}
	return nil
}

const storageColumns = `id, name, endpoint, region, bucket, prefix, access_key, secret_key, addressing, list_v1, direct_original, public_endpoint`

func scanStorage(row interface{ Scan(...any) error }) (s3Config, error) {
	var c s3Config
	var listV1, direct int
	err := row.Scan(&c.ID, &c.Name, &c.Endpoint, &c.Region, &c.Bucket, &c.Prefix, &c.AccessKey, &c.SecretKey, &c.Addressing, &listV1, &direct, &c.PublicEndpoint)
	c.ListV1 = listV1 != 0
	c.DirectOriginal = direct != 0
	return c, err
}

func (s *store) listStorages() ([]s3Config, error) {
	rows, err := s.db.Query(`SELECT ` + storageColumns + ` FROM storages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []s3Config
	for rows.Next() {
		c, err := scanStorage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *store) getStorage(id int64) (s3Config, error) {
	c, err := scanStorage(s.db.QueryRow(`SELECT `+storageColumns+` FROM storages WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return c, errStorageNotFound
	}
	return c, err
}

func storageOfPhoto(tx *sql.Tx, key string) (s3Config, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(keyOwner(key), "s3-"), 10, 64)
	if err != nil || id <= 0 || !strings.HasPrefix(key, storageKeyPrefix(id)) {
		return s3Config{}, errSourceNotConfigured
	}
	c, err := scanStorage(tx.QueryRow("SELECT "+storageColumns+" FROM storages WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return s3Config{}, errSourceNotConfigured
	}
	return c, err
}

func invalidateStoragePhotos(tx *sql.Tx, id int64) error {
	_, err := tx.Exec("UPDATE photos SET broken=1, source_version='', invalid_reason='', mime='', version_id='', object_key='' WHERE instr(rel_path,?)=1",
		storageKeyPrefix(id))
	return err
}

func (s *store) storageChanged() {
	s.cache.indexRevision.Add(1)
	s.cache.shareRevision.Add(1)
	s.cache.sourceRevision.Add(1)
	s.cache.albumRevision.Add(1)
	s.cache.wallRevision.Add(1)
}

// saveStorage inserts when c.ID is 0, otherwise updates. Changing the actual
// source hides the old index and retires its permits in the same transaction.
func (s *store) saveStorage(c s3Config) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var dup int64
	err = tx.QueryRow("SELECT id FROM storages WHERE endpoint=? AND bucket=? AND prefix=? AND id!=?",
		c.Endpoint, c.Bucket, c.Prefix, c.ID).Scan(&dup)
	if err == nil {
		return 0, invalid("这个 Bucket 和前缀已经添加过了")
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	if c.ID == 0 {
		res, err := tx.Exec("INSERT INTO storages (name, endpoint, region, bucket, prefix, access_key, secret_key, addressing, list_v1, direct_original, public_endpoint) VALUES (?,?,?,?,?,?,?,?,?,?,?)",
			c.Name, c.Endpoint, c.Region, c.Bucket, c.Prefix, c.AccessKey, c.SecretKey, c.Addressing, c.ListV1, c.DirectOriginal, c.PublicEndpoint)
		if err != nil {
			return 0, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return 0, err
		}
		return id, tx.Commit()
	}
	previous, err := scanStorage(tx.QueryRow("SELECT "+storageColumns+" FROM storages WHERE id=?", c.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errStorageNotFound
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec("UPDATE storages SET name=?, endpoint=?, region=?, bucket=?, prefix=?, access_key=?, secret_key=?, addressing=?, list_v1=?, direct_original=?, public_endpoint=? WHERE id=?",
		c.Name, c.Endpoint, c.Region, c.Bucket, c.Prefix, c.AccessKey, c.SecretKey, c.Addressing, c.ListV1, c.DirectOriginal, c.PublicEndpoint, c.ID)
	if err != nil {
		return 0, err
	}
	changed := storageScope(previous) != storageScope(c)
	if changed {
		if err := invalidateStoragePhotos(tx, c.ID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if changed {
		s.storageChanged()
	}
	return c.ID, nil
}

func (s *store) deleteStorage(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("DELETE FROM storages WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStorageNotFound
	}
	if err := invalidateStoragePhotos(tx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.storageChanged()
	return nil
}
