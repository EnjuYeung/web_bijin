package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/webp"
)

type legacyWallpaper struct {
	wallpaper
	photo photo
}

func (s *store) legacyWallpapers() ([]legacyWallpaper, error) {
	rows, err := s.db.Query("SELECT w.photo_id,w.profile,w.source_version,w.orientation,w.width,w.height,w.bytes,w.sha256,w.color,w.file," +
		"p.id,p.rel_path,p.display_path,p.size,p.mtime_unix,p.width,p.height,p.source_version FROM wallpapers w " +
		"JOIN photos p ON p.id=w.photo_id AND p.source_version=w.source_version " +
		"WHERE p.broken=0 AND p.width>0 AND p.height>0 AND p.mime<>'image/gif' AND NOT EXISTS (SELECT 1 FROM variants v WHERE v.photo_id=w.photo_id AND v.profile=w.profile AND v.source_version=p.source_version) ORDER BY w.photo_id,w.profile")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var old []legacyWallpaper
	for rows.Next() {
		var row legacyWallpaper
		p := &row.photo
		err := rows.Scan(&row.PhotoID, &row.Profile, &row.SourceVersion, &row.Orientation, &row.Width, &row.Height,
			&row.Bytes, &row.SHA256, &row.Color, &row.File, &p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix,
			&p.Width, &p.Height, &p.SourceVersion)
		if err != nil {
			return nil, err
		}
		old = append(old, row)
	}
	return old, rows.Err()
}

func migrateLegacyImages(ctx context.Context, s *store, t *thumbCache) error {
	mapping, err := s.backfillImageSources(ctx)
	if err != nil {
		return err
	}
	var thumbs int
	if thumbs, err = verifyLegacyThumbnails(ctx, s, t); err != nil {
		return err
	}
	walls, err := s.legacyWallpapers()
	if err != nil {
		return err
	}
	objects := make(map[string]bool)
	for _, row := range walls {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := importWallpaper(s, t, row); err != nil {
			return fmt.Errorf("legacy wallpaper photo %d (%s): %w", row.PhotoID, row.Profile, err)
		}
		objects[row.SHA256] = true
	}
	slog.Info("legacy images verified", "photos", mapping, "jpeg_thumbnails", thumbs, "wallpapers", len(walls), "objects", len(objects))
	return nil
}

func verifyLegacyThumbnails(ctx context.Context, s *store, t *thumbCache) (int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,rel_path,display_path,size,mtime_unix,width,height,source_version FROM photos WHERE "+visiblePhotos)
	if err != nil {
		return 0, err
	}
	var photos []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix, &p.Width, &p.Height, &p.SourceVersion); err != nil {
			rows.Close()
			return 0, err
		}
		photos = append(photos, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	var verified int
	for _, p := range photos {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		d, err := s.currentThumb(p.ID, p.SourceVersion)
		if err == nil && t.files.ready(d) {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		f, err := os.Open(t.path(p))
		if err != nil {
			return 0, fmt.Errorf("legacy thumbnail photo %d: %w", p.ID, err)
		}
		img, err := jpeg.Decode(f)
		f.Close()
		if err != nil {
			return 0, fmt.Errorf("legacy thumbnail photo %d could not decode", p.ID)
		}
		wantW, wantH := fitEdge(p.Width, p.Height, t.edge)
		if img.Bounds().Dx() != wantW || img.Bounds().Dy() != wantH {
			return 0, fmt.Errorf("legacy thumbnail photo %d has incorrect dimensions", p.ID)
		}
		verified++
	}
	return verified, nil
}

func importWallpaper(s *store, t *thumbCache, row legacyWallpaper) error {
	if !wallSHA.MatchString(row.SHA256) || row.File != wallFile(row.photo, row.Profile) {
		return errors.New("incorrect legacy filename or digest")
	}
	f, err := t.openWallpaper(row.wallpaper)
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := webp.DecodeConfig(f)
	if err != nil || size.Width != row.Width || size.Height != row.Height {
		return errors.New("incorrect WebP header or dimensions")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != row.SHA256 {
		return errors.New("legacy wallpaper digest mismatch")
	}
	d := derivative{sha: row.SHA256, w: row.Width, h: row.Height, bytes: row.Bytes}
	unlock := t.files.lock(d.sha)
	defer unlock()
	location := t.files.path(d.sha)
	if digest, err := digestFile(location); err != nil || digest != d.sha {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := t.files.publishFile(location, f); err != nil {
			return err
		}
	}
	return s.bindWallpaper(row.photo, madeWallpaper{profile: row.Profile, orientation: row.Orientation, color: row.Color}, d)
}

func (s *store) backfillImageSources(ctx context.Context) (int, error) {
	storages, err := s.listStorages()
	if err != nil {
		return 0, err
	}
	byOwner := make(map[string]*s3PhotoSource, len(storages))
	for _, c := range storages {
		src, err := newS3PhotoSource(c)
		if err != nil {
			return 0, fmt.Errorf("storage %d is invalid", c.ID)
		}
		byOwner[storageSourceID(c.ID)] = src
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,rel_path,storage_id,object_key FROM photos")
	if err != nil {
		return 0, err
	}
	type mapping struct {
		id, storageID   int64
		scope, key, old string
	}
	var pending []mapping
	for rows.Next() {
		var p photo
		var currentID int64
		var currentKey string
		if err := rows.Scan(&p.ID, &p.SourceKey, &currentID, &currentKey); err != nil {
			rows.Close()
			return 0, err
		}
		owner := keyOwner(p.SourceKey)
		src := byOwner[owner]
		if src == nil {
			rows.Close()
			return 0, fmt.Errorf("photo %d has no configured S3 storage", p.ID)
		}
		relative, ok := strings.CutPrefix(p.SourceKey, storageKeyPrefix(src.cfg.ID))
		key, err := src.objectKey(relative)
		if !ok || err != nil || (currentID != 0 && (currentID != src.cfg.ID || currentKey != key)) {
			rows.Close()
			return 0, fmt.Errorf("photo %d has inconsistent S3 key", p.ID)
		}
		pending = append(pending, mapping{p.ID, src.cfg.ID, storageScope(src.cfg), key, previousStorageScope(src.cfg)})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, m := range pending {
		if _, err := tx.Exec("UPDATE photos SET storage_id=?,object_key=? WHERE id=? AND storage_id=0",
			m.storageID, m.key, m.id); err != nil {
			return 0, err
		}
		if _, err := tx.Exec("UPDATE photo_shares SET source_scope=? WHERE photo_id=? AND source_scope=? AND token IS NOT NULL", m.scope, m.id, m.old); err != nil {
			return 0, err
		}
	}
	_, err = tx.Exec("UPDATE photos SET mime=(SELECT sh.mime FROM photo_shares sh WHERE sh.photo_id=photos.id) " +
		"WHERE mime='' AND EXISTS (SELECT 1 FROM photo_shares sh WHERE sh.photo_id=photos.id AND sh.source_key=photos.rel_path " +
		"AND sh.source_version=photos.source_version AND sh.size=photos.size AND sh.mime IN ('image/jpeg','image/png','image/webp','image/gif'))")
	if err != nil {
		return 0, err
	}
	if err := unbindGIFWallpapers(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(pending), nil
}

func runImageMaintenance(ctx context.Context, command string) error {
	data, err := filepath.Abs(envOr("DATA_DIR", "/data"))
	if err != nil {
		return err
	}
	cfg := config{DataDir: data}
	if _, err := os.Stat(cfg.DBPath()); err != nil {
		return err
	}
	lock, err := lockData(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := openStore(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	files := newThumbCache(cfg.ThumbDir(), cfg.WallDir(), nil, 4)
	files.store = st
	switch command {
	case "migrate-images":
		return migrateLegacyImages(ctx, st, files)
	case "gc-images-dry-run":
		n, err := files.collectUnused(ctx, st, time.Now(), true)
		slog.Info("derivative GC dry run", "eligible", n)
		return err
	case "export-legacy-images":
		return exportLegacyImages(ctx, st, files)
	default:
		return errors.New("unknown image maintenance command")
	}
}
