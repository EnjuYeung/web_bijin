package main

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func repairFixture(t *testing.T) (*shareHarness, photo, derivative, wallpaper) {
	t.Helper()
	h := newShareHarness(t, map[string][]byte{"a.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255})})
	p := h.photo(t, "a.jpg")
	thumb, err := h.st.currentThumb(p.ID, p.SourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	walls, err := h.st.wallpapersOf(p.ID)
	if err != nil || len(walls) != 1 {
		t.Fatalf("%d wallpapers, %v", len(walls), err)
	}
	return h, p, thumb, walls[0]
}

// eventually asks for path until it answers 200 or time is up.
func eventually(t *testing.T, h *shareHarness, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		res, body := shareEntry(t, h.srv, h.cookie, "GET", path, nil, nil)
		if res.StatusCode == 200 {
			return body
		}
		if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s answered %d, Cache-Control %q", path, res.StatusCode, res.Header.Get("Cache-Control"))
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not rebuilt", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLostThumbnailIsRebuiltUnderTheSameAddress(t *testing.T) {
	h, _, d, _ := repairFixture(t)
	path := h.thumbs.files.path(d.sha)
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	before := service.snapshot().Missing
	if got := eventually(t, h, derivativeURL("/thumb", d.sha)); !bytes.Equal(got, want) {
		t.Fatal("rebuilt thumbnail differs at the same address")
	}
	if service.snapshot().Missing == before {
		t.Fatal("lost thumbnail was not counted")
	}
}

func TestLostWallpaperAnswersAtOnceAndIsRebuilt(t *testing.T) {
	h, _, _, v := repairFixture(t)
	h.fake.mu.Lock()
	h.fake.delay = 200 * time.Millisecond
	h.fake.mu.Unlock()
	path := h.thumbs.files.path(v.SHA256)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	address := derivativeURL("/media", v.SHA256)
	res, _ := shareEntry(t, h.srv, nil, "GET", address, nil, nil)
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("lost wallpaper answered %d, Cache-Control %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	eventually(t, h, address)
	if sha, err := digestFile(path); err != nil || sha != v.SHA256 {
		t.Fatalf("rebuilt wallpaper: %v", err)
	}
}

// The daily run deletes what a removed photo left behind once the retention
// period is over, and nothing that another photo still uses.
func TestDailyCleanupDeletesOnlyUnusedFiles(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{
		"gone.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255}),
		"kept.jpg": gradientJPEG(900, 600, color.RGBA{200, 40, 10, 255}),
	})
	ctx := context.Background()
	files := func(name string) []string {
		t.Helper()
		p := h.photo(t, name)
		d, err := h.st.currentThumb(p.ID, p.SourceVersion)
		if err != nil {
			t.Fatal(err)
		}
		walls, err := h.st.wallpapersOf(p.ID)
		if err != nil || len(walls) != 1 {
			t.Fatalf("%d wallpapers, %v", len(walls), err)
		}
		return []string{h.thumbs.files.path(d.sha), h.thumbs.files.path(walls[0].SHA256)}
	}
	check := func(when string, paths []string, want bool) {
		t.Helper()
		for _, path := range paths {
			if _, err := os.Stat(path); (err == nil) != want {
				t.Fatalf("%s: file present should be %v: %v", when, want, err)
			}
		}
	}
	gone, kept := files("gone.jpg"), files("kept.jpg")
	if err := h.st.deleteByID(h.photo(t, "gone.jpg").ID); err != nil {
		t.Fatal(err)
	}
	before := service.snapshot().Collected
	h.sc.photos.cleanDerivatives(ctx, time.Now().Add(23*time.Hour))
	check("inside the retention period", gone, true)
	h.sc.photos.cleanDerivatives(ctx, time.Now().Add(25*time.Hour))
	check("after the retention period", gone, false)
	check("still in use", kept, true)
	if n := service.snapshot().Collected - before; n != 2 {
		t.Fatalf("counted %d deleted files, want 2", n)
	}
}

// Files of the old format go with their photo or its old content; those of a
// current photo and names the album never wrote stay.
func TestDailyCleanupDeletesOldFormatFiles(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{
		"gone.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255}),
		"kept.jpg": gradientJPEG(900, 600, color.RGBA{200, 40, 10, 255}),
	})
	gone, kept := h.photo(t, "gone.jpg"), h.photo(t, "kept.jpg")
	replaced := kept
	replaced.SourceVersion = "before"
	wall := func(p photo, profile string) string { return filepath.Join(h.thumbs.wallDir, wallFile(p, profile)) }
	unused := []string{h.thumbs.path(gone), wall(gone, "desktop-3840"), h.thumbs.path(replaced), wall(replaced, "mobile-1440")}
	used := []string{h.thumbs.path(kept), wall(kept, "desktop-3840"), filepath.Join(h.thumbs.dir, "note.jpg"),
		filepath.Join(h.thumbs.wallDir, filepath.Base(h.thumbs.path(gone))+".bak")}
	for _, path := range append(append([]string(nil), unused...), used...) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.st.deleteByID(gone.ID); err != nil {
		t.Fatal(err)
	}
	ctx, now := context.Background(), time.Now()
	if n, err := h.thumbs.collectUnused(ctx, h.st, now, true); err != nil || n != len(unused) {
		t.Fatalf("counted %d files, %v; want %d", n, err, len(unused))
	}
	for _, path := range unused {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("counting removed a file: %v", err)
		}
	}
	h.sc.photos.cleanDerivatives(ctx, now)
	for _, path := range unused {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", filepath.Base(path), err)
		}
	}
	for _, path := range used {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("removed a file it must keep: %v", err)
		}
	}
}

// Same-length damage passes the cheap check on each request; the daily audit
// compares the bytes, takes the file away from its address and rebuilds it.
func TestAuditReplacesDamagedFiles(t *testing.T) {
	h, _, d, v := repairFixture(t)
	ctx := context.Background()
	for _, sha := range []string{d.sha, v.SHA256} {
		path := h.thumbs.files.path(sha)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		damaged := append([]byte(nil), data...)
		damaged[len(damaged)/2] ^= 0xff
		if err := os.WriteFile(path, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		shard, err := strconv.ParseInt(sha[:2], 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		day := time.Unix(shard*86400, 0)
		if err := h.sc.photos.auditDerivatives(ctx, day); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Minute)
		for {
			got, err := os.ReadFile(path)
			if err == nil && bytes.Equal(got, data) {
				break
			}
			if err == nil && bytes.Equal(got, damaged) {
				t.Fatal("audit left the damaged bytes at the address")
			}
			if time.Now().After(deadline) {
				t.Fatalf("damaged file was not rebuilt: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// The wallpaper route is public, so a flood of requests for lost files must
// not queue an unlimited number of rebuilds.
func TestRepairQueueIsBoundedAndJoined(t *testing.T) {
	h, p, _, _ := repairFixture(t)
	h.fake.mu.Lock()
	h.fake.delay = 300 * time.Millisecond
	h.fake.mu.Unlock()
	if err := removeTestThumb(h.thumbs, p); err != nil {
		t.Fatal(err)
	}
	first := h.sc.photos.repair(p.ID)
	if first == nil || h.sc.photos.repair(p.ID) != first {
		t.Fatal("a second request started another rebuild of the same photo")
	}
	accepted := 0
	for id := int64(1000); id < 2000; id++ {
		if h.sc.photos.repair(id) != nil {
			accepted++
		}
	}
	if accepted == 1000 {
		t.Fatal("rebuild queue has no limit")
	}
	select {
	case <-first:
	case <-time.After(time.Minute):
		t.Fatal("rebuild did not finish")
	}
	if !h.thumbs.exists(p) {
		t.Fatal(fmt.Sprintf("photo %d still has no thumbnail", p.ID))
	}
}
