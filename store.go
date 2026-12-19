package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

type photo struct {
	ID            int64
	SourceKey     string
	RelPath       string
	Size          int64
	MtimeUnix     int64
	Width         int
	Height        int
	Broken        bool
	InvalidReason string
	SourceVersion string
	MIME          string
	VersionID     string
	StorageID     int64
	ObjectKey     string
	ThumbSHA      string
}

func (p photo) sourceKey() string {
	if p.SourceKey != "" {
		return p.SourceKey
	}
	return p.RelPath
}

type store struct {
	db    *sql.DB
	cache queryCaches
}

func openStore(path string) (*store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", filepath.ToSlash(path))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// The database holds object storage and recognition service keys, so keep it
	// owner-only like session.key.
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *store) Close() error {
	return s.db.Close()
}

func (s *store) migrate() error {
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS photos (
  id INTEGER PRIMARY KEY,
  rel_path TEXT NOT NULL UNIQUE,
  size INTEGER NOT NULL,
  mtime_unix INTEGER NOT NULL,
  width INTEGER NOT NULL DEFAULT 0,
  height INTEGER NOT NULL DEFAULT 0,
  broken INTEGER NOT NULL DEFAULT 0,
  source_version TEXT NOT NULL DEFAULT '',
  display_path TEXT NOT NULL DEFAULT '',
  album_path TEXT NOT NULL DEFAULT '',
  invalid_reason TEXT NOT NULL DEFAULT ''
);
DROP INDEX IF EXISTS photos_mtime;
`); err != nil {
		return err
	}
	hasVersion, err := s.hasColumn("photos", "source_version")
	if err != nil {
		return err
	}
	if !hasVersion {
		_, err = s.db.Exec(`ALTER TABLE photos ADD COLUMN source_version TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			return err
		}
	}
	hasDisplayPath, err := s.hasColumn("photos", "display_path")
	if err != nil {
		return err
	}
	if !hasDisplayPath {
		_, err = s.db.Exec(`ALTER TABLE photos ADD COLUMN display_path TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			return err
		}
		_, err = s.db.Exec(`UPDATE photos SET display_path = rel_path WHERE display_path = ''`)
		if err != nil {
			return err
		}
	}
	hasReason, err := s.hasColumn("photos", "invalid_reason")
	if err != nil {
		return err
	}
	if !hasReason {
		if _, err := s.db.Exec("ALTER TABLE photos ADD COLUMN invalid_reason TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if err := s.migratePhotoQueries(); err != nil {
		return err
	}
	if err := s.migrateStorages(); err != nil {
		return err
	}
	if err := s.migratePeople(); err != nil {
		return err
	}
	if err := s.migrateRecognizer(); err != nil {
		return err
	}
	if err := s.migrateWallpapers(); err != nil {
		return err
	}
	for _, column := range []struct{ name, typ string }{{"mime", "TEXT NOT NULL DEFAULT ''"}, {"version_id", "TEXT NOT NULL DEFAULT ''"}, {"storage_id", "INTEGER NOT NULL DEFAULT 0"}, {"object_key", "TEXT NOT NULL DEFAULT ''"}} {
		has, err := s.hasColumn("photos", column.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := s.db.Exec("ALTER TABLE photos ADD COLUMN " + column.name + " " + column.typ); err != nil {
				return err
			}
		}
	}
	if _, err := s.db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS photos_storage_key ON photos(storage_id,object_key) WHERE storage_id>0 AND object_key<>''"); err != nil {
		return err
	}
	if err := s.migrateDerivatives(); err != nil {
		return err
	}
	if err := unbindGIFWallpapers(s.db); err != nil {
		return err
	}
	if err := s.migrateShares(); err != nil {
		return err
	}
	return s.migrateBatches()
}

func (s *store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *store) getByID(id int64) (photo, bool, error) {
	var p photo
	var broken int
	err := s.db.QueryRow(
		`SELECT id, rel_path, display_path, size, mtime_unix, width, height, broken, source_version, invalid_reason, mime, version_id, storage_id, object_key FROM photos WHERE id = ?`,
		id,
	).Scan(&p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix, &p.Width, &p.Height, &broken, &p.SourceVersion, &p.InvalidReason, &p.MIME, &p.VersionID, &p.StorageID, &p.ObjectKey)
	if err == sql.ErrNoRows {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	p.Broken = broken != 0
	return p, true, nil
}

func (s *store) getBySourceKey(rel string) (photo, bool, error) {
	var p photo
	var broken int
	err := s.db.QueryRow(
		`SELECT id, rel_path, display_path, size, mtime_unix, width, height, broken, source_version, invalid_reason, mime, version_id, storage_id, object_key FROM photos WHERE rel_path = ?`,
		rel,
	).Scan(&p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix, &p.Width, &p.Height, &broken, &p.SourceVersion, &p.InvalidReason, &p.MIME, &p.VersionID, &p.StorageID, &p.ObjectKey)
	if err == sql.ErrNoRows {
		return photo{}, false, nil
	}
	if err != nil {
		return photo{}, false, err
	}
	p.Broken = broken != 0
	return p, true, nil
}

// savePhoto commits the result of reading one source object. scope names the
// storage it was read from (sourceSet.scope). When that storage was deleted or
// pointed somewhere else meanwhile, nothing is saved: the scan that follows the
// change indexes what the new place holds.
func (s *store) savePhoto(p photo, scope string, thumb *derivative) (int64, error) {
	key := p.sourceKey()
	existing, _, err := s.getBySourceKey(key)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Only the local adapter of the tests has photos without a storage; main
	// refuses to start on such an index.
	if keyOwner(key) != localSourceID {
		c, err := storageOfPhoto(tx, key)
		if err != nil {
			return 0, err
		}
		if storageScope(c) != scope {
			return 0, errSourceChanged
		}
		source, err := newS3PhotoSource(c)
		if err != nil {
			return 0, err
		}
		p.StorageID = c.ID
		p.ObjectKey, err = source.objectKey(strings.TrimPrefix(key, storageKeyPrefix(c.ID)))
		if err != nil {
			return 0, err
		}
	}
	var id int64
	err = tx.QueryRow(`
INSERT INTO photos (id, rel_path, display_path, size, mtime_unix, width, height, broken, source_version, album_path, invalid_reason, mime, version_id, storage_id, object_key)
VALUES ((SELECT MAX(COALESCE((SELECT MAX(id) FROM photos),0),COALESCE((SELECT MAX(photo_id) FROM photo_shares),0))+1),
        ?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(rel_path) DO UPDATE SET
 display_path=excluded.display_path, size=excluded.size, mtime_unix=excluded.mtime_unix,
 width=excluded.width, height=excluded.height, broken=excluded.broken,
 source_version=excluded.source_version, album_path=excluded.album_path, invalid_reason=excluded.invalid_reason,
 mime=excluded.mime, version_id=excluded.version_id, storage_id=excluded.storage_id, object_key=excluded.object_key
RETURNING id`,
		key, p.RelPath, p.Size, p.MtimeUnix, p.Width, p.Height, p.Broken, p.SourceVersion, photoAlbumID(p.RelPath),
		p.InvalidReason, p.MIME, p.VersionID, p.StorageID, p.ObjectKey).Scan(&id)
	if err != nil {
		return 0, err
	}
	if thumb != nil {
		if err := bindDerivative(tx, id, p.SourceVersion, thumbProfile, "", "", *thumb); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	p.ID = id
	s.photoChanged(existing, p)
	if thumb != nil && existing.SourceVersion == p.SourceVersion {
		// The photo's ordering is unchanged, but album covers embed the URL.
		s.cache.albumRevision.Add(1)
	}
	return id, nil
}

// unmappedPhotos counts visible photos without a storage and object key. The
// service does not start on them, since no original could be opened.
func (s *store) unmappedPhotos() (n int, err error) {
	err = s.db.QueryRow("SELECT COUNT(*) FROM photos WHERE (storage_id=0 OR object_key='') AND " + visiblePhotos).Scan(&n)
	return n, err
}

func (s *store) maxID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM photos`).Scan(&id)
	return id, err
}

func (s *store) deleteByID(id int64) error {
	before, _, err := s.getByID(id)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM wallpapers WHERE photo_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM photos WHERE id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.photoChanged(before, photo{})
	return nil
}

// missingPhotos selects rows up to id `upTo` that were not seen in this scan,
// except rows of sources whose listing failed. Rows of a removed storage are
// always removed; rows added after the scan started are left alone.
func (s *store) missingPhotos(keep map[string]struct{}, failed map[string]bool, upTo int64) ([]photo, error) {
	rows, err := s.db.Query(`SELECT id, rel_path, display_path, source_version FROM photos WHERE id <= ?`, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gone []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.ID, &p.SourceKey, &p.RelPath, &p.SourceVersion); err != nil {
			return nil, err
		}
		if _, ok := keep[p.SourceKey]; !ok && !failed[keyOwner(p.SourceKey)] {
			gone = append(gone, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return gone, nil
}

func (s *store) countOK() (int, error) {
	index, err := s.photoIndex()
	if err != nil {
		return 0, err
	}
	return len(index.ids), nil
}

type ownerCount struct {
	OK     int
	Broken int
}

// countByOwner counts visible and confirmed-unreadable photos per source
// ("local", "s3-<id>"). Rows reserved for an image still being processed have
// no version yet and are not counted.
func (s *store) countByOwner() (map[string]ownerCount, error) {
	return s.cache.owners.get(&s.cache.sourceRevision, func(uint64) (map[string]ownerCount, error) {
		return s.loadOwnerCounts()
	})
}

func (s *store) loadOwnerCounts() (map[string]ownerCount, error) {
	rows, err := s.db.Query(`SELECT rel_path, broken=0 AND width>0 AND height>0 FROM photos WHERE broken=0 OR source_version != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]ownerCount)
	for rows.Next() {
		var key string
		var ok bool
		if err := rows.Scan(&key, &ok); err != nil {
			return nil, err
		}
		c := out[keyOwner(key)]
		if ok {
			c.OK++
		} else {
			c.Broken++
		}
		out[keyOwner(key)] = c
	}
	return out, rows.Err()
}
