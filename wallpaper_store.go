package main

import (
	"context"
	"database/sql"
)

func (s *store) migrateWallpapers() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS wallpapers (
  photo_id INTEGER NOT NULL,
  profile TEXT NOT NULL,
  source_version TEXT NOT NULL,
  orientation TEXT NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  bytes INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  color TEXT NOT NULL,
  file TEXT NOT NULL,
  PRIMARY KEY (photo_id, profile)
);
CREATE INDEX IF NOT EXISTS wallpapers_sha256 ON wallpapers(sha256);
`)
	return err
}

// wallCurrent keeps wallpapers of removed, broken or changed photos out, and
// those of GIFs, whose name may say otherwise.
const wallRows = `(
 SELECT v.photo_id,v.profile,v.source_version,v.orientation,o.width,o.height,o.bytes,v.sha256,v.color,'' AS file
 FROM variants v JOIN objects o USING (sha256) WHERE v.profile IN ('desktop-3840','mobile-1440')
 UNION ALL
 SELECT l.photo_id,l.profile,l.source_version,l.orientation,l.width,l.height,l.bytes,l.sha256,l.color,l.file
 FROM wallpapers l WHERE NOT EXISTS (SELECT 1 FROM variants v WHERE v.photo_id=l.photo_id AND v.profile=l.profile)
)`

const wallCurrent = ` FROM ` + wallRows + ` w JOIN photos p ON p.id = w.photo_id
 WHERE p.broken = 0 AND p.width > 0 AND p.height > 0 AND w.source_version = p.source_version AND p.mime <> 'image/gif'`

// unbindGIFWallpapers removes the wallpapers of photos found to be GIFs from
// both tables; their thumbnails stay. Photos indexed before formats were
// recorded got wallpapers by file name.
func unbindGIFWallpapers(db interface {
	Exec(string, ...any) (sql.Result, error)
}) error {
	for _, table := range []string{"variants", "wallpapers"} {
		if _, err := db.Exec("DELETE FROM " + table + " WHERE profile<>'" + thumbProfile + "' AND photo_id IN (SELECT id FROM photos WHERE mime='image/gif')"); err != nil {
			return err
		}
	}
	return nil
}

// recordFormat keeps the format read from a photo's own bytes. A GIF loses the
// wallpapers made for its file name in the same transaction.
func (s *store) recordFormat(ctx context.Context, p photo, mime string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE photos SET mime=? WHERE id=? AND rel_path=? AND source_version=? AND size=? AND mime='' AND broken=0",
		mime, p.ID, p.sourceKey(), p.SourceVersion, p.Size)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err // replaced, removed or recorded meanwhile
	}
	if mime == "image/gif" {
		if err := unbindGIFWallpapers(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	learned := p
	learned.MIME = mime
	if learned.wantsWallpaper() != p.wantsWallpaper() {
		s.cache.wallRevision.Add(1)
	}
	return nil
}

func (s *store) wallpaperByHash(sha string) (v wallpaper, err error) {
	err = s.db.QueryRow(`SELECT w.photo_id,w.profile,w.source_version,w.sha256,w.file,w.bytes,w.width,w.height`+
		wallCurrent+` AND w.sha256=? ORDER BY w.file LIMIT 1`, sha).
		Scan(&v.PhotoID, &v.Profile, &v.SourceVersion, &v.SHA256, &v.File, &v.Bytes, &v.Width, &v.Height)
	return v, err
}

func (s *store) wallpapersOf(photoID int64) ([]wallpaper, error) {
	rows, err := s.db.Query(`SELECT photo_id, profile, source_version, orientation, width, height, bytes, sha256, color, file
	  FROM `+wallRows+` WHERE photo_id = ?`, photoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wallpaper
	for rows.Next() {
		var v wallpaper
		if err := rows.Scan(&v.PhotoID, &v.Profile, &v.SourceVersion, &v.Orientation, &v.Width, &v.Height,
			&v.Bytes, &v.SHA256, &v.Color, &v.File); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *store) deleteWallpapers(photoID int64) error {
	_, err := s.db.Exec(`DELETE FROM wallpapers WHERE photo_id = ?`, photoID)
	if err == nil {
		s.cache.wallRevision.Add(1)
	}
	return err
}

// wallStats is what the settings page shows about wallpapers.
type wallStats struct {
	Photos    int   `json:"photos"`
	Ready     int   `json:"ready"`
	Landscape int   `json:"landscape"`
	Portrait  int   `json:"portrait"`
	Square    int   `json:"square"`
	Bytes     int64 `json:"bytes"`
}

func (s *store) wallpaperStats() (wallStats, error) {
	return s.cache.wallStats.get(&s.cache.wallRevision, func(uint64) (wallStats, error) {
		return s.loadWallpaperStats()
	})
}

func (s *store) loadWallpaperStats() (wallStats, error) {
	var st wallStats
	tx, err := s.db.Begin()
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	photos, err := tx.Query("SELECT display_path, mime FROM photos WHERE " + visiblePhotos)
	if err != nil {
		return st, err
	}
	for photos.Next() {
		var p photo
		if err := photos.Scan(&p.RelPath, &p.MIME); err != nil {
			photos.Close()
			return st, err
		}
		if p.wantsWallpaper() {
			st.Photos++
		}
	}
	err = photos.Err()
	photos.Close()
	if err != nil {
		return st, err
	}
	rows, err := tx.Query(`SELECT w.photo_id, w.orientation, w.bytes` + wallCurrent)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	seen := map[int64]bool{}
	for rows.Next() {
		var id, size int64
		var orientation string
		if err := rows.Scan(&id, &orientation, &size); err != nil {
			return st, err
		}
		st.Bytes += size
		if seen[id] {
			continue
		}
		seen[id] = true
		st.Ready++
		switch orientation {
		case "landscape":
			st.Landscape++
		case "portrait":
			st.Portrait++
		default:
			st.Square++
		}
	}
	return st, rows.Err()
}
