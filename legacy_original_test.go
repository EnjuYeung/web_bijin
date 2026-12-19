package main

import (
	"context"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// forgetFormats puts photos back to how rows from before formats look.
func forgetFormats(t *testing.T, s *store) {
	t.Helper()
	if _, err := s.db.Exec("UPDATE photos SET mime=''"); err != nil {
		t.Fatal(err)
	}
}

// objectReads lists the original GETs sent to the fake storage with their range.
func objectReads(f *fakeS3) func() []string {
	var mu sync.Mutex
	var seen []string
	f.mu.Lock()
	f.beforeServe = func(r *http.Request) {
		if r.Method == http.MethodGet {
			mu.Lock()
			seen = append(seen, r.Header.Get("Range"))
			mu.Unlock()
		}
	}
	f.mu.Unlock()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// Storage labels follow the file name, so a PNG named .jpg is labelled JPEG.
// The shared address must still carry the real format.
func TestShareOfMislabelledLegacyOriginalUsesRealFormat(t *testing.T) {
	png := shareFormats(t)["b.png"]
	h := newShareHarness(t, map[string][]byte{"a.jpg": png})
	h.fake.mislabel = map[string]string{"a.jpg": "image/jpeg"}
	forgetFormats(t, h.st)
	reads := objectReads(h.fake)
	link := h.share(t, "a.jpg")
	if !strings.HasSuffix(link.Path, ".png") {
		t.Fatalf("share of a PNG got %s", filepath.Ext(link.Path))
	}
	if got := reads(); len(got) != 1 || got[0] != fmt.Sprintf("bytes=0-%d", min(len(png)-1, 511)) {
		t.Fatalf("reads of the original: %v", got)
	}
	if p := h.photo(t, "a.jpg"); p.MIME != "image/png" {
		t.Fatalf("recorded format %q", p.MIME)
	}
	res, body := shareRequest(t, h.srv, nil, "GET", link.Path, nil, nil)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" || string(body) != string(png) {
		t.Fatalf("shared PNG answered %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
}

func TestFormatsOfLegacyPhotosAreRecordedFromTheirFirstBytes(t *testing.T) {
	files := map[string][]byte{}
	want := map[string]string{}
	for name, data := range shareFormats(t) {
		// Every name ends in .jpg whatever the bytes are.
		key := strings.ReplaceAll(name, ".", "-") + ".jpg"
		files[key], want[key] = data, http.DetectContentType(data)
	}
	h := newShareHarness(t, files)
	h.fake.mislabel = map[string]string{}
	for key := range files {
		h.fake.mislabel[key] = "image/jpeg"
	}
	forgetFormats(t, h.st)
	ctx := context.Background()

	h.fake.setDown(true)
	if learned, failed, err := h.sc.photos.learnFormats(ctx); err != nil || learned != 0 || failed != int64(len(files)) {
		t.Fatalf("storage down: learned %d failed %d err %v", learned, failed, err)
	}
	h.fake.setDown(false)
	reads := objectReads(h.fake)
	if learned, failed, err := h.sc.photos.learnFormats(ctx); err != nil || learned != int64(len(files)) || failed != 0 {
		t.Fatalf("learned %d failed %d err %v", learned, failed, err)
	}
	for key, mime := range want {
		if p := h.photo(t, key); p.MIME != mime {
			t.Fatalf("%s recorded as %q, want %q", key, p.MIME, mime)
		}
	}
	got := reads()
	if len(got) != len(files) {
		t.Fatalf("%d reads for %d photos", len(got), len(files))
	}
	for _, r := range got {
		if !strings.HasPrefix(r, "bytes=0-") {
			t.Fatalf("whole original read: %q", r)
		}
	}
	if learned, failed, err := h.sc.photos.learnFormats(ctx); err != nil || learned+failed != 0 || len(reads()) != len(files) {
		t.Fatalf("second pass: learned %d failed %d err %v", learned, failed, err)
	}
}

func TestFormatIsNotRecordedForAReplacedOriginal(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	forgetFormats(t, h.st)
	p := h.photo(t, "a.jpg")
	if err := os.WriteFile(filepath.Join(h.root, "a.jpg"), tinyJPEG(120, 70), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sc.photos.learnOriginalFormat(context.Background(), p); !shareSourceChanged(err) {
		t.Fatalf("replaced original: %v", err)
	}
	if p := h.photo(t, "a.jpg"); p.MIME != "" {
		t.Fatalf("recorded %q for bytes that are gone", p.MIME)
	}
}

// Copying a link again after the original was replaced ends the old link,
// even before a scan has seen the replacement.
func TestSharingAReplacedOriginalEndsItsOldLink(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24), "b.jpg": tinyJPEG(24, 32)})
	link, other := h.share(t, "a.jpg"), h.share(t, "b.jpg")
	p := h.photo(t, "a.jpg")
	if err := os.WriteFile(filepath.Join(h.root, "a.jpg"), tinyJPEG(120, 70), 0o644); err != nil {
		t.Fatal(err)
	}
	res, _ := shareRequest(t, h.srv, h.cookie, "POST", fmt.Sprintf("/api/photos/%d/share", p.ID),
		map[string]any{"version": link.Version, "generation": link.Generation}, nil)
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("share of a replaced original answered %d", res.StatusCode)
	}
	sh, err := h.st.shareForPhoto(p.ID)
	if err != nil || sh.Token != "" || sh.Generation <= link.Generation {
		t.Fatalf("old permit still open: generation %d, %v", sh.Generation, err)
	}
	if res, _ := shareEntry(t, h.srv, nil, "GET", link.Path, nil, nil); res.StatusCode != http.StatusNotFound {
		t.Fatalf("old link answered %d", res.StatusCode)
	}
	if res, _ := shareEntry(t, h.srv, nil, "GET", other.Path, nil, nil); res.StatusCode != http.StatusFound {
		t.Fatalf("another photo's link answered %d", res.StatusCode)
	}
}

func TestDataDirectoryHasOneOwner(t *testing.T) {
	dir := t.TempDir()
	first, err := lockData(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockData(dir); err == nil {
		second.Close()
		t.Fatal("two processes could use one data directory")
	}
	first.Close()
	again, err := lockData(dir)
	if err != nil {
		t.Fatalf("directory stayed locked: %v", err)
	}
	again.Close()
}

// A storage full of unreadable originals neither holds up another storage nor
// its own readable ones.
func TestFormatBackfillGetsPastUnreadableOriginals(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	cfg := newFakeS3(t, "other").config()
	cfg.ID = 0
	id, err := h.st.saveStorage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	storages, err := h.st.listStorages()
	if err != nil {
		t.Fatal(err)
	}
	h.sources.useStorages(storages)
	const gone = formatMaxFailures + 10
	plant := func(storage int64) {
		for i := range gone {
			key := fmt.Sprintf("gone%d.jpg", i)
			if _, err := h.st.upsert(photo{SourceKey: storageKeyPrefix(storage) + key, RelPath: key, Width: 32, Height: 24, Size: 100, SourceVersion: "v"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx := context.Background()
	forgetFormats(t, h.st)
	plant(id)
	learned, failed, err := h.sc.photos.learnFormats(ctx)
	if err != nil || learned != 1 || failed < formatMaxFailures || failed > formatMaxFailures+formatReaders {
		t.Fatalf("learned %d failed %d err %v", learned, failed, err)
	}
	if p := h.photo(t, "a.jpg"); p.MIME != "image/jpeg" {
		t.Fatalf("healthy storage waited: %q", p.MIME)
	}

	// Now the same inside one storage: the newest photos are tried first and
	// all fail, so the next pass has to go on behind them.
	forgetFormats(t, h.st)
	plant(1)
	if learned, _, err := h.sc.photos.learnFormats(ctx); err != nil || learned != 0 {
		t.Fatalf("first pass learned %d, %v", learned, err)
	}
	if learned, _, err := h.sc.photos.learnFormats(ctx); err != nil || learned != 1 || h.photo(t, "a.jpg").MIME != "image/jpeg" {
		t.Fatalf("second pass learned %d, %v", learned, err)
	}
}

// gifWithWallpapers is a GIF named .jpg with the wallpapers an earlier release
// made for it, next to a real JPEG.
func gifWithWallpapers(t *testing.T) (h *shareHarness, moving, still photo) {
	t.Helper()
	h = newShareHarness(t, map[string][]byte{"a.jpg": shareFormats(t)["d.gif"], "b.jpg": gradientJPEG(1200, 700, color.RGBA{30, 60, 90, 255})})
	forgetFormats(t, h.st)
	moving, still = h.photo(t, "a.jpg"), h.photo(t, "b.jpg")
	made := madeWallpaper{profile: "desktop-3840", orientation: "landscape", color: "#00abcc"}
	if err := h.thumbs.files.publish(casTestImage(t), 16, 12, func(d derivative) error { return h.st.bindWallpaper(moving, made, d) }); err != nil {
		t.Fatal(err)
	}
	tx, err := h.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := insertLegacyWallpaper(tx, wallpaper{PhotoID: moving.ID, Profile: "mobile-1440", SourceVersion: moving.SourceVersion, Orientation: "portrait",
		Width: 12, Height: 16, Bytes: 9, SHA256: strings.Repeat("a", 64), Color: "#00abcc", File: "old.webp"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if walls, err := h.st.wallpapersOf(moving.ID); err != nil || len(walls) != 2 {
		t.Fatalf("planted %d wallpapers, %v", len(walls), err)
	}
	return h, moving, still
}

func onlyStillWallpapers(t *testing.T, h *shareHarness, moving, still photo, left int) {
	t.Helper()
	// First: picking at random notices a stale list by itself.
	if stats, err := h.st.wallpaperStats(); err != nil || stats.Photos != 1 || stats.Ready != 1 || stats.Portrait != 0 {
		t.Fatalf("statistics %+v, %v", stats, err)
	}
	for range 40 {
		if v, ok, err := h.sc.photos.pickWallpaper(wallFilter{}); err != nil || !ok || v.PhotoID != still.ID {
			t.Fatalf("picked photo %d, want %d: %v %v", v.PhotoID, still.ID, ok, err)
		}
	}
	if walls, err := h.st.wallpapersOf(moving.ID); err != nil || len(walls) != left {
		t.Fatalf("%d wallpapers of the GIF left, want %d: %v", len(walls), left, err)
	}
	if walls, err := h.st.wallpapersOf(still.ID); err != nil || len(walls) == 0 {
		t.Fatalf("the JPEG lost its wallpapers: %v", err)
	}
	for _, p := range []photo{moving, still} {
		if ready, err := h.thumbs.thumbReady(p); err != nil || !ready {
			t.Fatalf("photo %d lost its thumbnail: %v", p.ID, err)
		}
	}
}

func TestLegacyGIFLosesItsWallpapers(t *testing.T) {
	ctx := context.Background()
	t.Run("when its format is recorded", func(t *testing.T) {
		h, moving, still := gifWithWallpapers(t)
		// Fills the cached list, which must not outlive the change.
		if stats, err := h.st.wallpaperStats(); err != nil || stats.Ready != 2 {
			t.Fatalf("before: %+v, %v", stats, err)
		}
		if _, _, err := h.sc.photos.pickWallpaper(wallFilter{}); err != nil {
			t.Fatal(err)
		}
		if learned, failed, err := h.sc.photos.learnFormats(ctx); err != nil || learned != 2 || failed != 0 {
			t.Fatalf("learned %d failed %d err %v", learned, failed, err)
		}
		onlyStillWallpapers(t, h, moving, still, 0)
		h.sc.run(ctx)
		onlyStillWallpapers(t, h, moving, still, 0)
	})
	t.Run("when the release that recorded it left them", func(t *testing.T) {
		h, moving, still := gifWithWallpapers(t)
		if _, err := h.st.db.Exec("UPDATE photos SET mime=CASE id WHEN ? THEN 'image/gif' ELSE 'image/jpeg' END", moving.ID); err != nil {
			t.Fatal(err)
		}
		h.st.cache.wallRevision.Add(1)
		onlyStillWallpapers(t, h, moving, still, 2) // never handed out, even before the cleanup
		h.srv.Close()
		h.st.Close()
		h.start(t)
		onlyStillWallpapers(t, h, moving, still, 0)
	})
	t.Run("when a scan reads it again", func(t *testing.T) {
		h := newShareHarness(t, map[string][]byte{"a.jpg": shareFormats(t)["d.gif"]})
		forgetFormats(t, h.st)
		h.sc.run(ctx)
		h.sc.photos.later.Wait()
		p := h.photo(t, "a.jpg")
		if walls, err := h.st.wallpapersOf(p.ID); err != nil || len(walls) != 0 || p.MIME != "image/gif" {
			t.Fatalf("format %q, %d wallpapers, %v", p.MIME, len(walls), err)
		}
	})
	t.Run("and gets no new ones", func(t *testing.T) {
		h := newShareHarness(t, map[string][]byte{"a.jpg": shareFormats(t)["d.gif"]})
		p := h.photo(t, "a.jpg")
		made := madeWallpaper{profile: "desktop-3840", orientation: "landscape", color: "#00abcc"}
		err := h.thumbs.files.publish(casTestImage(t), 16, 12, func(d derivative) error { return h.st.bindWallpaper(p, made, d) })
		if err == nil {
			t.Fatal("a GIF got a wallpaper")
		}
	})
}

// The file name may be wrong about the format. Nothing keeps an address that
// promises a guessed one.
func TestPrivateOriginalFollowsTheRecordedFormat(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": shareFormats(t)["b.png"]})
	forgetFormats(t, h.st)
	p := h.photo(t, "a.jpg")
	ask := func(mime, cache, seconds string) string {
		t.Helper()
		res, _ := getOriginal(t, h.srv, h.cookie, p.ID)
		link, err := res.Location()
		if err != nil || res.StatusCode != http.StatusFound || res.Header.Get("Cache-Control") != cache ||
			link.Query().Get("response-content-type") != mime || link.Query().Get("X-Amz-Expires") != seconds {
			t.Fatalf("want %s for %s s with %q, got %d %q: %v", mime, seconds, cache, res.StatusCode, res.Header.Get("Cache-Control"), err)
		}
		return link.String()
	}
	ask("image/jpeg", "no-store", "300")
	if _, _, err := h.sc.photos.learnFormats(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := ask("image/png", "private, max-age=3600", "86400")
	if again := ask("image/png", "private, max-age=3600", "86400"); again != first {
		t.Fatal("a known address was signed twice")
	}
}

func TestFirstShareOfLegacyPhotoReadsMetadataOnce(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	forgetFormats(t, h.st)
	start := len(h.fake.log())
	link := h.share(t, "a.jpg")
	if heads, gets := h.fake.sent(start, "HEAD"), h.fake.sent(start, "GET"); heads != 1 || gets != 1 {
		t.Fatalf("first share sent %d HEAD and %d GET: %v", heads, gets, h.fake.log()[start:])
	}
	shareChange(t, h.srv, h.cookie, h.photo(t, "a.jpg").ID, link, true)
	start = len(h.fake.log())
	h.share(t, "a.jpg")
	if heads, gets := h.fake.sent(start, "HEAD"), h.fake.sent(start, "GET"); heads != 1 || gets != 0 {
		t.Fatalf("second share sent %d HEAD and %d GET", heads, gets)
	}
}

// The original may be replaced between its metadata and its first bytes.
func TestFirstShareDoesNotMixTwoOriginals(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	forgetFormats(t, h.st)
	p := h.photo(t, "a.jpg")
	state := shareState(t, h.srv, h.cookie, p.ID)
	onShareHEAD(h.fake, func() {
		if err := os.WriteFile(filepath.Join(h.root, "a.jpg"), shareFormats(t)["b.png"], 0o644); err != nil {
			t.Error(err)
		}
	})
	res, _ := shareEntry(t, h.srv, h.cookie, "POST", fmt.Sprintf("/api/photos/%d/share", p.ID), map[string]any{"version": state.Version, "generation": state.Generation}, nil)
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("share across a replacement answered %d", res.StatusCode)
	}
	if sh, err := h.st.shareForPhoto(p.ID); err != nil || sh.Token != "" {
		t.Fatalf("a link was made: %v", err)
	}
	if got := h.photo(t, "a.jpg").MIME; got == "image/png" && h.photo(t, "a.jpg").SourceVersion == p.SourceVersion {
		t.Fatal("the new format was recorded for the old original")
	}
}
