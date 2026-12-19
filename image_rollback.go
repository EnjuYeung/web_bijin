package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/disintegration/imaging"
)

// Export runs with the service stopped and works from the latest database.
// It never replays an older permit snapshot.
func exportLegacyImages(ctx context.Context, s *store, t *thumbCache) error {
	configs, err := s.listStorages()
	if err != nil {
		return err
	}
	sources := newSourceSet(nil)
	sources.useStorages(configs)
	t.source = sources
	if err := exportLegacyThumbnails(ctx, s, t); err != nil {
		return err
	}
	if err := exportLegacyWallpapers(ctx, s, t); err != nil {
		return err
	}
	return exportLegacyShares(ctx, s, sources)
}

func exportLegacyThumbnails(ctx context.Context, s *store, t *thumbCache) error {
	rows, err := s.db.QueryContext(ctx, "SELECT p.id,p.rel_path,p.source_version,p.size,p.mtime_unix FROM variants v"+
		currentDerivative+" AND v.profile='thumb-720'")
	if err != nil {
		return err
	}
	var photos []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.ID, &p.SourceKey, &p.SourceVersion, &p.Size, &p.MtimeUnix); err != nil {
			rows.Close()
			return err
		}
		photos = append(photos, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	count := 0
	for _, p := range photos {
		path := t.path(p)
		if f, err := os.Open(path); err == nil {
			_, decodeErr := jpeg.DecodeConfig(f)
			f.Close()
			if decodeErr == nil {
				continue
			}
		}
		if err := restoreLegacyThumbnail(ctx, t, p, path); err != nil {
			return fmt.Errorf("restore thumbnail for photo %d: %w", p.ID, err)
		}
		count++
	}
	slog.Info("legacy thumbnails exported", "restored", count)
	return nil
}

func restoreLegacyThumbnail(ctx context.Context, t *thumbCache, p photo, path string) error {
	sources := t.source.(*sourceSet)
	object, err := sources.Stat(ctx, p.SourceKey)
	if err != nil {
		return err
	}
	if object.Version != p.SourceVersion || object.Size != p.Size {
		return errSourceChanged
	}
	f, err := t.readVersion(ctx, object)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	img, err := t.decodeImage(ctx, f)
	if err != nil {
		return err
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	tw, th := fitEdge(w, h, t.edge)
	if tw != w || th != h {
		img = imaging.Resize(img, tw, th, imaging.Lanczos)
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		pw.CloseWithError(jpeg.Encode(pw, img, &jpeg.Options{Quality: 80}))
	}()
	return t.files.publishFile(path, pr)
}

func exportLegacyWallpapers(ctx context.Context, s *store, t *thumbCache) error {
	rows, err := s.db.QueryContext(ctx, "SELECT w.photo_id,w.profile,w.source_version,w.orientation,w.width,w.height,w.bytes,w.sha256,w.color,w.file,p.size,p.mtime_unix"+wallCurrent)
	if err != nil {
		return err
	}
	var walls []wallpaper
	for rows.Next() {
		var v wallpaper
		var p photo
		err := rows.Scan(&v.PhotoID, &v.Profile, &v.SourceVersion, &v.Orientation, &v.Width, &v.Height,
			&v.Bytes, &v.SHA256, &v.Color, &v.File, &p.Size, &p.MtimeUnix)
		if err != nil {
			rows.Close()
			return err
		}
		p.ID, p.SourceVersion = v.PhotoID, v.SourceVersion
		if v.File == "" {
			dest := wallFile(p, v.Profile)
			if err := exportWallpaperFile(t, v, dest); err != nil {
				rows.Close()
				return err
			}
			v.File = dest
		}
		walls = append(walls, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM wallpapers"); err != nil {
		return err
	}
	for _, v := range walls {
		err := insertLegacyWallpaper(tx, v)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("legacy wallpapers exported", "references", len(walls))
	return nil
}

func exportWallpaperFile(t *thumbCache, v wallpaper, dest string) error {
	path := filepath.Join(t.wallDir, dest)
	if sha, err := digestFile(path); err == nil && sha == v.SHA256 {
		return nil
	}
	f, err := t.openWallpaper(v)
	if err != nil {
		return fmt.Errorf("read wallpaper for photo %d: %w", v.PhotoID, err)
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != v.SHA256 {
		return fmt.Errorf("incorrect wallpaper bytes for photo %d", v.PhotoID)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return t.files.publishFile(path, f)
}

func exportLegacyShares(ctx context.Context, s *store, sources *sourceSet) error {
	rows, err := s.db.QueryContext(ctx, "SELECT photo_id FROM photo_shares WHERE token IS NOT NULL ORDER BY photo_id")
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	type update struct {
		permit photoShare
		digest string
		scope  string
	}
	var updates []update
	sharing := newShareAPI(s, sources)
	for _, id := range ids {
		sh, err := s.shareForPhoto(id)
		if err != nil {
			return err
		}
		if sh.Token == "" {
			continue
		}
		digest := sh.Digest
		if digest == "" {
			p, ok, err := s.getByID(sh.PhotoID)
			if err != nil || !ok {
				return fmt.Errorf("cannot export original for photo %d", id)
			}
			digest, err = digestOriginal(ctx, sharing, p, sh)
			if err != nil {
				return fmt.Errorf("cannot verify original for photo %d: %T", id, err)
			}
		}
		src, _, err := sources.originalSource(sh.SourceKey)
		if err != nil {
			return fmt.Errorf("storage of the share of photo %d: %w", id, err)
		}
		updates = append(updates, update{sh, digest, previousStorageScope(src.cfg)})
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, u := range updates {
		if _, err := tx.Exec("UPDATE photo_shares SET source_scope=?,sha256=? WHERE photo_id=? AND token=? AND generation=?",
			u.scope, u.digest, u.permit.PhotoID, u.permit.Token, u.permit.Generation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("legacy shares exported", "active", len(updates))
	return nil
}

func digestOriginal(ctx context.Context, sharing *shareAPI, p photo, sh photoShare) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	src, object, _, err := sharing.checkOriginal(ctx, p, sh)
	if err != nil {
		return "", err
	}
	f, err := src.OpenVersion(ctx, object)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, object.Size+1))
	if err != nil {
		return "", err
	}
	if n != object.Size {
		return "", errSourceChanged
	}
	if _, _, _, err := sharing.checkOriginal(ctx, p, sh); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func insertLegacyWallpaper(tx *sql.Tx, v wallpaper) error {
	_, err := tx.Exec("INSERT INTO wallpapers (photo_id,profile,source_version,orientation,width,height,bytes,sha256,color,file) VALUES (?,?,?,?,?,?,?,?,?,?)",
		v.PhotoID, v.Profile, v.SourceVersion, v.Orientation, v.Width, v.Height, v.Bytes, v.SHA256, v.Color, v.File)
	return err
}
