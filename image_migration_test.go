package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/disintegration/imaging"
)

// releasedScope spells out what the previous release stored, without the code
// under test: "s3-<id>:<endpoint>:<bucket>:<prefix>".
func releasedScope(c s3Config) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("s3-%d:%s:%s:%s", c.ID, c.Endpoint, c.Bucket, c.Prefix)))
	return hex.EncodeToString(sum[:])
}

func (h *shareHarness) config(t *testing.T) s3Config {
	t.Helper()
	storages, err := h.st.listStorages()
	if err != nil || len(storages) != 1 {
		t.Fatalf("%d storages, %v", len(storages), err)
	}
	return storages[0]
}

func TestMigrationPreservesActiveAndRevokedShareGenerations(t *testing.T) {
	s := queryStore(t)
	fake := newFakeS3(t, "jan")
	c := fake.config()
	c.ID = 0
	var err error
	c.ID, err = s.saveStorage(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		name   string
		token  any
		broken bool
	}{{"shared.jpg", "legacy-token", false}, {"broken.jpg", nil, true}} {
		key := storageKeyPrefix(c.ID) + sample.name
		res, err := s.db.Exec("INSERT INTO photos (rel_path,display_path,width,height,size,mtime_unix,source_version,broken) VALUES (?,?,32,24,900,120,'s3:previous',?)",
			key, sample.name, sample.broken)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if _, err = s.db.Exec("UPDATE photo_shares SET token=?,generation=7,source_key=?,source_version='s3:previous',source_scope=?,size=900,mime='image/jpeg',extension='jpg' WHERE photo_id=?",
			sample.token, key, releasedScope(c), id); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		count, err := s.backfillImageSources(context.Background())
		if err != nil || count != 2 {
			t.Fatalf("migration %d %v", count, err)
		}
	}
	for _, name := range []string{"shared.jpg", "broken.jpg"} {
		p, _, err := s.getBySourceKey(storageKeyPrefix(c.ID) + name)
		if err != nil || p.ObjectKey != name || p.StorageID != c.ID {
			t.Fatalf("incorrect mapping for %s: %v", name, err)
		}
		permit, err := s.shareForPhoto(p.ID)
		if err != nil || permit.Generation != 7 {
			t.Fatalf("migration changed permit generation for %s", name)
		}
		if name == "shared.jpg" && (permit.Token != "legacy-token" || permit.Scope != storageScope(c)) {
			t.Fatal("migration changed the active permit")
		}
		if name == "broken.jpg" && permit.Token != "" {
			t.Fatal("migration reenabled a revoked permit")
		}
	}
}

// makeLegacy turns an indexed harness into the data directory the previous
// release leaves behind: JPEG thumbnails and wallpaper files named after the
// photo, no shared files, no storage mapping, formats or new share scope.
func makeLegacy(t *testing.T, h *shareHarness) map[string]wallpaper {
	t.Helper()
	walls := map[string]wallpaper{}
	rows, err := h.st.db.Query("SELECT rel_path FROM photos ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	rows.Close()
	for _, key := range keys {
		p := h.photo(t, key)
		original, err := os.ReadFile(filepath.Join(h.root, strings.TrimPrefix(key, storageKeyPrefix(1))))
		if err != nil {
			t.Fatal(err)
		}
		img, _, err := image.Decode(bytes.NewReader(original))
		if err != nil {
			t.Fatal(err)
		}
		w, hi := fitEdge(p.Width, p.Height, h.thumbs.edge)
		var thumb bytes.Buffer
		if err := jpeg.Encode(&thumb, imaging.Resize(img, w, hi, imaging.Lanczos), nil); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(h.thumbs.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.thumbs.path(p), thumb.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		made, err := h.st.wallpapersOf(p.ID)
		if err != nil || len(made) != 1 {
			t.Fatalf("%s has %d wallpapers: %v", key, len(made), err)
		}
		v := made[0]
		data, err := os.ReadFile(h.thumbs.files.path(v.SHA256))
		if err != nil {
			t.Fatal(err)
		}
		v.File = wallFile(p, v.Profile)
		file := filepath.Join(h.thumbs.wallDir, v.File)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		tx, err := h.st.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := insertLegacyWallpaper(tx, v); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		walls[strings.TrimPrefix(key, storageKeyPrefix(1))] = v
	}
	for _, q := range []string{"DELETE FROM variants", "DELETE FROM objects", "UPDATE photos SET storage_id=0,object_key='',mime=''"} {
		if _, err := h.st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.st.db.Exec("UPDATE photo_shares SET source_scope=? WHERE token IS NOT NULL", releasedScope(h.config(t))); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(h.thumbs.files.dir); err != nil {
		t.Fatal(err)
	}
	return walls
}

func legacyFixture(t *testing.T) (*shareHarness, map[string]wallpaper, shareResponse, shareResponse) {
	t.Helper()
	h := newShareHarness(t, map[string][]byte{
		"a.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255}),
		"b.jpg": gradientJPEG(800, 1300, color.RGBA{90, 60, 30, 255}),
	})
	open := h.share(t, "a.jpg")
	stopped := h.share(t, "b.jpg")
	shareChange(t, h.srv, h.cookie, h.photo(t, "b.jpg").ID, stopped, true)
	return h, makeLegacy(t, h), open, stopped
}

// A migration keeps every public address, reads nothing from the storage and
// can run again after it was interrupted or finished.
func TestLegacyImagesMigrateInPlace(t *testing.T) {
	h, walls, open, stopped := legacyFixture(t)
	ctx := context.Background()
	requests := len(h.fake.log())
	for range 2 {
		if err := migrateLegacyImages(ctx, h.st, h.thumbs); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.fake.log(); len(got) != requests {
		t.Fatalf("migration asked the storage: %v", got[requests:])
	}
	for name, old := range walls {
		p := h.photo(t, name)
		if p.StorageID != 1 || p.ObjectKey != name {
			t.Fatalf("%s mapped to storage %d key %q", name, p.StorageID, p.ObjectKey)
		}
		res, body := shareEntry(t, h.srv, nil, "GET", derivativeURL("/media", old.SHA256), nil, nil)
		sum := sha256.Sum256(body)
		if res.StatusCode != 200 || hex.EncodeToString(sum[:]) != old.SHA256 {
			t.Fatalf("wallpaper address of %s answered %d", name, res.StatusCode)
		}
		res, body = shareEntry(t, h.srv, h.cookie, "GET", fmt.Sprintf("/thumb/%d", p.ID), nil, nil)
		if res.StatusCode != 200 || http.DetectContentType(body) != "image/jpeg" {
			t.Fatalf("legacy thumbnail of %s answered %d", name, res.StatusCode)
		}
	}
	var variants, objects int
	if err := h.st.db.QueryRow("SELECT (SELECT COUNT(*) FROM variants),(SELECT COUNT(*) FROM objects)").Scan(&variants, &objects); err != nil || variants != 2 || objects != 2 {
		t.Fatalf("%d variants, %d objects, %v", variants, objects, err)
	}
	if res, _ := shareRequest(t, h.srv, nil, "GET", open.Path, nil, nil); res.StatusCode != 200 {
		t.Fatalf("open share answered %d", res.StatusCode)
	}
	if res, _ := shareEntry(t, h.srv, nil, "GET", stopped.Path, nil, nil); res.StatusCode != 404 {
		t.Fatalf("stopped share answered %d", res.StatusCode)
	}
}

func TestMigrationStopsAtDamagedLegacyFiles(t *testing.T) {
	for _, sample := range []struct {
		name   string
		damage func(*shareHarness, photo, wallpaper) error
	}{
		{"wallpaper of the same length", func(h *shareHarness, _ photo, v wallpaper) error {
			path := filepath.Join(h.thumbs.wallDir, v.File)
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			data[len(data)-5] ^= 0xff
			return os.WriteFile(path, data, 0o600)
		}},
		{"missing wallpaper", func(h *shareHarness, _ photo, v wallpaper) error {
			return os.Remove(filepath.Join(h.thumbs.wallDir, v.File))
		}},
		{"truncated thumbnail", func(h *shareHarness, p photo, _ wallpaper) error {
			return os.Truncate(h.thumbs.path(p), 40)
		}},
		{"thumbnail of another size", func(h *shareHarness, p photo, _ wallpaper) error {
			return os.WriteFile(h.thumbs.path(p), tinyJPEG(32, 24), 0o600)
		}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			h, walls, _, _ := legacyFixture(t)
			v := walls["b.jpg"]
			if err := sample.damage(h, h.photo(t, "b.jpg"), v); err != nil {
				t.Fatal(err)
			}
			if err := migrateLegacyImages(context.Background(), h.st, h.thumbs); err == nil {
				t.Fatal("migration accepted a damaged file")
			}
			// The old row stays for the previous release; nothing new may
			// point at the damaged file.
			var bound int
			if err := h.st.db.QueryRow("SELECT COUNT(*) FROM variants WHERE photo_id=?", v.PhotoID).Scan(&bound); err != nil || bound != 0 {
				t.Fatalf("%d references to a damaged photo: %v", bound, err)
			}
		})
	}
}

// The export gives the previous release files and rows it can serve, and a
// link stopped since the migration stays stopped.
func TestLegacyExportKeepsStoppedSharesStopped(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{
		"a.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255}),
		"b.jpg": gradientJPEG(800, 1300, color.RGBA{90, 60, 30, 255}),
	})
	open, stopped := h.share(t, "a.jpg"), h.share(t, "b.jpg")
	shareChange(t, h.srv, h.cookie, h.photo(t, "b.jpg").ID, stopped, true)
	for range 2 {
		if err := exportLegacyImages(context.Background(), h.st, h.thumbs); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a.jpg", "b.jpg"} {
		p := h.photo(t, name)
		raw, err := os.ReadFile(h.thumbs.path(p))
		if err != nil {
			t.Fatal(err)
		}
		size, err := jpeg.DecodeConfig(bytes.NewReader(raw))
		if w, hi := fitEdge(p.Width, p.Height, h.thumbs.edge); err != nil || size.Width != w || size.Height != hi {
			t.Fatalf("%s exported a %dx%d thumbnail: %v", name, size.Width, size.Height, err)
		}
		var file, want string
		if err := h.st.db.QueryRow("SELECT file,sha256 FROM wallpapers WHERE photo_id=?", p.ID).Scan(&file, &want); err != nil {
			t.Fatal(err)
		}
		if got, err := digestFile(filepath.Join(h.thumbs.wallDir, file)); err != nil || got != want || file != wallFile(p, wallProfilesFor(p.Width, p.Height)[0].Name) {
			t.Fatalf("%s exported wallpaper %q: %v", name, file, err)
		}
	}
	var token sql.NullString
	var digest, scope string
	read := func(name string) {
		t.Helper()
		if err := h.st.db.QueryRow("SELECT token,sha256,source_scope FROM photo_shares WHERE photo_id=?", h.photo(t, name).ID).Scan(&token, &digest, &scope); err != nil {
			t.Fatal(err)
		}
	}
	read("a.jpg")
	original := sha256.Sum256(gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255}))
	if !token.Valid || !strings.Contains(open.Path, token.String) || digest != hex.EncodeToString(original[:]) || scope != releasedScope(h.config(t)) {
		t.Fatal("open share cannot be used by the previous release")
	}
	read("b.jpg")
	if token.Valid {
		t.Fatal("export reopened a stopped share")
	}
}

func TestLegacyExportRefusesAReplacedSharedOriginal(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255})})
	h.share(t, "a.jpg")
	if err := exportLegacyThumbnails(context.Background(), h.st, func() *thumbCache { h.thumbs.source = h.sources; return h.thumbs }()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.root, "a.jpg"), tinyJPEG(32, 24), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exportLegacyImages(context.Background(), h.st, h.thumbs); err == nil {
		t.Fatal("export recorded a digest for bytes nobody shared")
	}
}

// Old JPEG thumbnails have no recorded length. An empty one counts as missing
// everywhere: it is never answered as an image and is made again.
func TestEmptyLegacyThumbnailIsMadeAgain(t *testing.T) {
	h, _, _, _ := legacyFixture(t)
	a, b := h.photo(t, "a.jpg"), h.photo(t, "b.jpg")
	for _, p := range []photo{a, b} {
		if err := os.Truncate(h.thumbs.path(p), 0); err != nil {
			t.Fatal(err)
		}
		if ready, err := h.thumbs.thumbReady(p); err != nil || ready {
			t.Fatalf("empty thumbnail is ready: %v", err)
		}
		if f, _, err := h.thumbs.open(p); err == nil || !errors.Is(err, errDerivativeUnavailable) {
			f.Close()
			t.Fatalf("empty thumbnail opened: %v", err)
		}
	}
	address := func(p photo) string { return fmt.Sprintf("/thumb/%d?v=%s", p.ID, photoVersion(p)) }
	if body := eventually(t, h, address(a)); len(body) == 0 || http.DetectContentType(body) != "image/webp" {
		t.Fatalf("rebuilt thumbnail has %d bytes", len(body))
	}
	h.fake.setDown(true)
	res, body := shareEntry(t, h.srv, h.cookie, "GET", address(b), nil, nil)
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Cache-Control") != "no-store" || len(body) == 0 {
		t.Fatalf("with the storage down: %d, Cache-Control %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
}
