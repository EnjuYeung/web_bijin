package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const thumbProfile = "thumb-720"
const derivativeRetention = 24 * time.Hour
const derivativeCache = "max-age=31536000, immutable"

type derivative struct {
	sha   string
	w, h  int
	bytes int64
}

type derivativeFiles struct {
	dir, temporary string
	locks          [256]sync.Mutex
}

func newDerivativeFiles(dataDir string) *derivativeFiles {
	return &derivativeFiles{dir: filepath.Join(dataDir, "objects"), temporary: filepath.Join(dataDir, "tmp")}
}

func (c *derivativeFiles) path(sha string) string {
	return filepath.Join(c.dir, sha[:2], sha+".webp")
}

func (c *derivativeFiles) lock(sha string) func() {
	i, _ := hex.DecodeString(sha[:2])
	mu := &c.locks[i[0]]
	mu.Lock()
	return mu.Unlock
}

func (c *derivativeFiles) open(d derivative) (*os.File, error) {
	if !wallSHA.MatchString(d.sha) {
		return nil, errors.New("invalid derivative digest")
	}
	f, err := os.Open(c.path(d.sha))
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && st.Mode().IsRegular() && st.Size() == d.bytes {
		return f, nil
	}
	f.Close()
	if err != nil {
		return nil, err
	}
	return nil, errors.New("invalid derivative file size or type")
}

func (c *derivativeFiles) ready(d derivative) bool {
	f, err := c.open(d)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func digestFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// publish holds the digest's lock until bind finishes. A failed bind can
// leave an orphan on disk, but never exposes an incomplete file through SQLite.
func (c *derivativeFiles) publish(data []byte, w, h int, bind func(derivative) error) error {
	sum := sha256.Sum256(data)
	d := derivative{sha: hex.EncodeToString(sum[:]), w: w, h: h, bytes: int64(len(data))}
	unlock := c.lock(d.sha)
	defer unlock()
	path := c.path(d.sha)
	got, err := digestFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if got != d.sha {
		if err := c.publishFile(path, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	return bind(d)
}

func (c *derivativeFiles) publishFile(path string, data io.Reader) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(c.temporary, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(c.temporary, "derivative-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = io.Copy(file, data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	// A durable database reference must not outlive the rename or its shard.
	if err := syncDirectory(dir); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dir))
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (s *store) migrateDerivatives() error {
	_, err := s.db.Exec(
		"CREATE TABLE IF NOT EXISTS objects (" +
			"sha256 TEXT PRIMARY KEY, mime TEXT NOT NULL CHECK (mime = 'image/webp')," +
			"width INTEGER NOT NULL CHECK (width > 0), height INTEGER NOT NULL CHECK (height > 0)," +
			"bytes INTEGER NOT NULL CHECK (bytes > 0), created_at INTEGER NOT NULL, unreferenced_at INTEGER);" +
			"CREATE TABLE IF NOT EXISTS variants (" +
			"photo_id INTEGER NOT NULL REFERENCES photos(id), profile TEXT NOT NULL," +
			"source_version TEXT NOT NULL, sha256 TEXT NOT NULL REFERENCES objects(sha256)," +
			"orientation TEXT NOT NULL, color TEXT NOT NULL, PRIMARY KEY(photo_id,profile)," +
			"CHECK (profile IN ('thumb-720','desktop-3840','mobile-1440')));" +
			"CREATE TABLE IF NOT EXISTS derivative_orphans (sha256 TEXT PRIMARY KEY, first_seen INTEGER NOT NULL);" +
			"CREATE INDEX IF NOT EXISTS variants_sha ON variants(sha256, profile);" +
			"CREATE INDEX IF NOT EXISTS objects_unref ON objects(unreferenced_at) WHERE unreferenced_at IS NOT NULL;" +
			"CREATE TRIGGER IF NOT EXISTS variants_bind AFTER INSERT ON variants BEGIN " +
			"UPDATE objects SET unreferenced_at = NULL WHERE sha256 = NEW.sha256;" +
			"DELETE FROM derivative_orphans WHERE sha256 = NEW.sha256; END;" +
			"CREATE TRIGGER IF NOT EXISTS variants_unbind AFTER DELETE ON variants BEGIN " +
			"UPDATE objects SET unreferenced_at = unixepoch() WHERE sha256 = OLD.sha256 " +
			"AND NOT EXISTS (SELECT 1 FROM variants WHERE sha256 = OLD.sha256); END;" +
			"CREATE TRIGGER IF NOT EXISTS photos_delete_variants BEFORE DELETE ON photos BEGIN " +
			"DELETE FROM variants WHERE photo_id = OLD.id; END;" +
			"CREATE TRIGGER IF NOT EXISTS photos_change_variants AFTER UPDATE ON photos " +
			"WHEN NEW.source_version <> OLD.source_version OR NEW.broken <> 0 OR NEW.size <> OLD.size BEGIN " +
			"DELETE FROM variants WHERE photo_id = OLD.id; END;")
	return err
}

func bindDerivative(tx *sql.Tx, id int64, version, profile, orientation, color string, d derivative) error {
	if _, err := tx.Exec("INSERT OR IGNORE INTO objects (sha256,mime,width,height,bytes,created_at,unreferenced_at) "+
		"VALUES (?,'image/webp',?,?,?,unixepoch(),unixepoch())", d.sha, d.w, d.h, d.bytes); err != nil {
		return err
	}
	var matches int
	if err := tx.QueryRow("SELECT COUNT(*) FROM objects WHERE sha256=? AND width=? AND height=? AND bytes=?",
		d.sha, d.w, d.h, d.bytes).Scan(&matches); err != nil {
		return err
	}
	if matches != 1 {
		return errors.New("conflicting derivative metadata")
	}
	// Explicit delete/insert runs the same reference accounting on replacement
	// as an ordinary unlink, including when two profiles share one object.
	if _, err := tx.Exec("DELETE FROM variants WHERE photo_id=? AND profile=?", id, profile); err != nil {
		return err
	}
	_, err := tx.Exec("INSERT INTO variants (photo_id,profile,source_version,sha256,orientation,color) VALUES (?,?,?,?,?,?)",
		id, profile, version, d.sha, orientation, color)
	return err
}

func (s *store) bindWallpaper(p photo, m madeWallpaper, d derivative) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var matches int
	err = tx.QueryRow("SELECT COUNT(*) FROM photos WHERE id=? AND rel_path=? AND source_version=? AND size=? AND mime<>'image/gif' AND "+visiblePhotos,
		p.ID, p.sourceKey(), p.SourceVersion, p.Size).Scan(&matches)
	if err != nil {
		return err
	}
	if matches != 1 {
		return errSourceChanged
	}
	if err := bindDerivative(tx, p.ID, p.SourceVersion, m.profile, m.orientation, m.color, d); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.cache.wallRevision.Add(1)
	return nil
}

const currentDerivative = " JOIN photos p ON p.id=v.photo_id AND p.source_version=v.source_version" +
	" JOIN objects o ON o.sha256=v.sha256 WHERE p.broken=0 AND p.width>0 AND p.height>0"

func (s *store) currentThumb(id int64, version string) (d derivative, err error) {
	err = s.db.QueryRow("SELECT o.sha256,o.width,o.height,o.bytes FROM variants v"+currentDerivative+
		" AND v.photo_id=? AND v.source_version=? AND v.profile='thumb-720'", id, version).
		Scan(&d.sha, &d.w, &d.h, &d.bytes)
	return d, err
}

func (s *store) derivativeByHash(sha string, private bool) (d derivative, err error) {
	err = s.db.QueryRow("SELECT o.sha256,o.width,o.height,o.bytes FROM variants v"+currentDerivative+
		" AND v.sha256=? AND (v.profile='thumb-720')=? LIMIT 1", sha, private).
		Scan(&d.sha, &d.w, &d.h, &d.bytes)
	return d, err
}

func (s *store) derivativeOwners(sha string, private bool) ([]photo, error) {
	rows, err := s.db.Query("SELECT DISTINCT p.id,p.rel_path,p.source_version FROM variants v"+currentDerivative+
		" AND v.sha256=? AND (v.profile='thumb-720')=?", sha, private)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var photos []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.ID, &p.SourceKey, &p.SourceVersion); err != nil {
			return nil, err
		}
		photos = append(photos, p)
	}
	return photos, rows.Err()
}

// unusedObject matches files no photo has used since the given time.
const unusedObject = "unreferenced_at<=? AND NOT EXISTS (SELECT 1 FROM variants v WHERE v.sha256=objects.sha256)"

// collect deletes every file unused for the retention period, or only counts
// them. The list is taken once for a fixed time, so a run covers the whole
// backlog and ends however long it takes.
func (c *derivativeFiles) collect(ctx context.Context, s *store, now time.Time, dryRun bool) (int, error) {
	cutoff := now.Add(-derivativeRetention).Unix()
	rows, err := s.db.QueryContext(ctx, "SELECT sha256 FROM objects WHERE "+unusedObject+" ORDER BY unreferenced_at", cutoff)
	if err != nil {
		return 0, err
	}
	var hashes []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			rows.Close()
			return 0, err
		}
		hashes = append(hashes, sha)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, sha := range hashes {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if !wallSHA.MatchString(sha) {
			return removed, errors.New("invalid digest in object index")
		}
		if dryRun {
			removed++
			continue
		}
		deleted, err := c.collectObject(ctx, s, sha, cutoff)
		if deleted {
			removed++
		}
		if err != nil {
			return removed, fmt.Errorf("collect derivative: %w", err)
		}
	}
	orphans, err := c.collectOrphans(ctx, s, now, dryRun)
	return removed + orphans, err
}

// collectObject checks again under the publishers' lock: a photo may have
// started using the file since the list was taken.
func (c *derivativeFiles) collectObject(ctx context.Context, s *store, sha string, cutoff int64) (bool, error) {
	unlock := c.lock(sha)
	defer unlock()
	res, err := s.db.ExecContext(ctx, "DELETE FROM objects WHERE sha256=? AND "+unusedObject, sha, cutoff)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); n == 0 {
		return false, err
	}
	if err := os.Remove(c.path(sha)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	return true, nil
}

func (c *derivativeFiles) collectOrphans(ctx context.Context, s *store, now time.Time, dryRun bool) (int, error) {
	// Take an inventory in one read. A new publisher can race this snapshot,
	// so every potential orphan is checked under the same lock as its writer.
	rows, err := s.db.QueryContext(ctx, "SELECT sha256 FROM objects")
	if err != nil {
		return 0, err
	}
	known := make(map[string]bool)
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			rows.Close()
			return 0, err
		}
		known[sha] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	removed := 0
	shards, err := os.ReadDir(c.dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(c.dir, shard.Name()))
		if err != nil {
			return removed, err
		}
		for _, entry := range files {
			if err := ctx.Err(); err != nil {
				return removed, err
			}
			sha, ok := parseDerivativePath(shard.Name(), entry.Name())
			if !ok || known[sha] || !entry.Type().IsRegular() {
				continue
			}
			unlock := c.lock(sha)
			collected, err := c.collectOrphan(ctx, s, now, sha, dryRun)
			unlock()
			if err != nil {
				return removed, err
			}
			if collected {
				removed++
			}
		}
	}
	return removed, nil
}

func (c *derivativeFiles) collectOrphan(ctx context.Context, s *store, now time.Time, sha string, dryRun bool) (bool, error) {
	var known int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM objects WHERE sha256=?", sha).Scan(&known); err != nil || known != 0 {
		return false, err
	}
	var firstSeen int64
	err := s.db.QueryRowContext(ctx, "SELECT first_seen FROM derivative_orphans WHERE sha256=?", sha).Scan(&firstSeen)
	if errors.Is(err, sql.ErrNoRows) {
		if !dryRun {
			_, err = s.db.ExecContext(ctx, "INSERT INTO derivative_orphans (sha256,first_seen) VALUES (?,?)", sha, now.Unix())
			return false, err
		}
		return false, nil
	}
	if err != nil || firstSeen > now.Add(-derivativeRetention).Unix() {
		return false, err
	}
	if !dryRun {
		if err := os.Remove(c.path(sha)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		_, err = s.db.ExecContext(ctx, "DELETE FROM derivative_orphans WHERE sha256=?", sha)
	}
	return err == nil, err
}
