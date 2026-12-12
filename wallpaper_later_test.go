package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureLogs sends the default logger to JSON for one test. Read the lines
// only after the work that logs has finished.
func captureLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func() []map[string]any {
		var out []map[string]any
		for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var line map[string]any
			if err := json.Unmarshal([]byte(raw), &line); err != nil {
				t.Fatalf("log line %q: %v", raw, err)
			}
			out = append(out, line)
		}
		return out
	}
}

// spooled lists the originals still kept for wallpapers.
func spooled(th *thumbCache) []string {
	files, _ := filepath.Glob(filepath.Join(th.dir, ".source-*"))
	return files
}

// wallpapersDone waits for the wallpapers put off, then checks every key is
// in the album with its wallpapers and no original is kept any more. Call it
// once no pass that could put off more is running.
func wallpapersDone(t *testing.T, st *store, th *thumbCache, sc *scanner, keys ...string) {
	t.Helper()
	sc.photos.later.Wait()
	for _, key := range keys {
		p, ok, err := st.getBySourceKey(storageKeyPrefix(1) + key)
		if err != nil || !ok || p.Broken {
			t.Fatalf("%s not in the album: %+v %v", key, p, err)
		}
		if ready, err := sc.photos.wallpapersReady(p); err != nil || !ready {
			t.Fatalf("%s has no wallpapers: %v", key, err)
		}
	}
	if kept := spooled(th); len(kept) != 0 {
		t.Fatalf("originals still kept: %v", kept)
	}
}

// While other photos wait, a photo enters the album and its wallpapers follow
// once nothing is waiting; the last photo of the batch makes them at once. The
// original is read once either way, also when the first photo is notified
// again while its wallpapers wait.
func TestBusyPhotosReachAlbumBeforeWallpapers(t *testing.T) {
	logs := captureLogs(t)
	f, st, th, sc := s3Harness(t, 1, nil) // one slot: the photos queue behind each other
	f.delay = 200 * time.Millisecond
	h := testHub(t, sc)
	keys := []string{"a.jpg", "b.jpg", "c.jpg"}
	for i, key := range keys {
		f.put(key, fixtureJPEG(color.RGBA{uint8(60 * i), 20, 30, 255}))
	}
	for _, key := range keys {
		deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", key))
	}
	first := waitPublished(t, st, keys...)
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", first.RelPath))
	h.wg.Wait()
	wallpapersDone(t, st, th, sc, keys...)

	lines := logs()
	published := map[string]int{} // key -> index of its line publishing the photo
	var order []string
	again := 0
	later := map[string]int{}
	for i, l := range lines {
		path, _ := l["path"].(string)
		switch {
		case l["msg"] == "storage event" && l["album_ms"] != nil:
			published[path] = i
			order = append(order, path)
		case l["msg"] == "storage event":
			// The second notification finds the photo published and its
			// wallpapers queued: no read.
			if path != first.RelPath || number(t, l, "get") != 0 || l["wallpapers"] != "later" {
				t.Fatalf("second notification of %s: %v", first.RelPath, l)
			}
			again++
		case l["msg"] == "wallpapers later":
			later[path] = i
		}
	}
	if len(order) != 3 || again != 1 || order[0] != first.RelPath {
		t.Fatalf("want each photo published once, %s first, and one more pass for it; got %v and %d", first.RelPath, order, again)
	}
	last := order[2]
	for _, key := range order[:2] {
		l := lines[published[key]]
		if l["wallpapers"] != "later" || l["wallpaper_ms"] != nil {
			t.Fatalf("%s entered the album while others waited, its wallpapers should come later: %v", key, l)
		}
		i, ok := later[key]
		if !ok {
			t.Fatalf("no wallpapers later line for %s", key)
		}
		if i < published[last] {
			t.Fatalf("wallpapers of %s were made before %s entered the album", key, last)
		}
		if number(t, lines[i], "wallpaper_ms") < number(t, l, "album_ms") || number(t, lines[i], "get") != 0 {
			t.Fatalf("wallpapers later for %s: %v", key, lines[i])
		}
	}
	if l := lines[published[last]]; l["wallpapers"] != nil || l["wallpaper_ms"] == nil {
		t.Fatalf("with nothing waiting, %s should make its wallpapers at once: %v", last, l)
	}
	if _, ok := later[last]; ok {
		t.Fatalf("%s made its wallpapers twice", last)
	}
	for _, key := range keys {
		if gets := sentToFake(f, "GET", key); gets != 1 {
			t.Fatalf("%s: original read %d times", key, gets)
		}
	}
}

// waitPublished waits for the first of the keys to be in the album.
func waitPublished(t *testing.T, st *store, keys ...string) photo {
	t.Helper()
	var first photo
	waitFor(t, func() bool {
		for _, key := range keys {
			if p, ok, _ := st.getBySourceKey(storageKeyPrefix(1) + key); ok && !p.Broken {
				first = p
				return true
			}
		}
		return false
	})
	return first
}

func wallpaperFiles(t *testing.T, th *thumbCache, id int64) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(th.wallDir, fmt.Sprintf("%d-*.webp", id)))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A photo deleted while its wallpapers wait gets none: the waiting work finds
// it gone and drops its kept original.
func TestWallpapersLaterSkipRemovedPhoto(t *testing.T) {
	f, st, th, sc := s3Harness(t, 1, nil)
	f.delay = 300 * time.Millisecond
	h := testHub(t, sc)
	f.put("a.jpg", fixtureJPEG(color.RGBA{10, 20, 30, 255}))
	f.put("b.jpg", fixtureJPEG(color.RGBA{30, 20, 10, 255}))
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", "a.jpg"))
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", "b.jpg"))
	gone := waitPublished(t, st, "a.jpg", "b.jpg")
	other := "b.jpg"
	if gone.RelPath == "b.jpg" {
		other = "a.jpg"
	}
	f.del(gone.RelPath)
	deliver(t, h, testEventToken, eventBody("s3:ObjectRemoved:Delete", gone.RelPath))
	h.wg.Wait()
	wallpapersDone(t, st, th, sc, other)
	if _, ok, _ := st.getBySourceKey(gone.SourceKey); ok {
		t.Fatal("removed photo still indexed")
	}
	// SQLite may give the freed ID to the other photo: look at this version only.
	rows, _ := st.wallpapersOf(gone.ID)
	for _, r := range rows {
		if r.SourceVersion == gone.SourceVersion {
			t.Fatalf("removed photo has a wallpaper row %+v", r)
		}
	}
	for _, file := range wallpaperFiles(t, th, gone.ID) {
		if strings.HasPrefix(filepath.Base(file), fmt.Sprintf("%d-%s-", gone.ID, photoVersion(gone))) {
			t.Fatalf("removed photo has a wallpaper file %s", file)
		}
	}
}

// A photo replaced while its wallpapers wait ends with the wallpapers of the
// new version only.
func TestWallpapersLaterSkipReplacedVersion(t *testing.T) {
	f, st, th, sc := s3Harness(t, 1, nil)
	f.delay = 300 * time.Millisecond
	h := testHub(t, sc)
	f.put("a.jpg", fixtureJPEG(color.RGBA{10, 20, 30, 255}))
	f.put("b.jpg", fixtureJPEG(color.RGBA{30, 20, 10, 255}))
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", "a.jpg"))
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", "b.jpg"))
	old := waitPublished(t, st, "a.jpg", "b.jpg")
	f.put(old.RelPath, fixtureJPEG(color.RGBA{200, 200, 30, 255}))
	deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", old.RelPath))
	h.wg.Wait()
	wallpapersDone(t, st, th, sc, "a.jpg", "b.jpg")
	current, _, _ := st.getBySourceKey(old.SourceKey)
	if current.ID != old.ID || current.SourceVersion == old.SourceVersion {
		t.Fatalf("replacement not indexed: before %+v after %+v", old, current)
	}
	rows, _ := st.wallpapersOf(current.ID)
	for _, r := range rows {
		if r.SourceVersion != current.SourceVersion {
			t.Fatalf("wallpaper row of the replaced version: %+v", r)
		}
	}
	for _, file := range wallpaperFiles(t, th, current.ID) {
		if !strings.HasPrefix(filepath.Base(file), fmt.Sprintf("%d-%s-", current.ID, photoVersion(current))) {
			t.Fatalf("wallpaper file of the replaced version: %s", file)
		}
	}
}

// putS3 uploads one photo through the upload API and confirms it.
func (a *uploadTestApp) putS3(t *testing.T, rel string, data []byte) string {
	t.Helper()
	p := a.prepare(t, "s3-1", rel, len(data))
	req, _ := http.NewRequest(http.MethodPut, p.URL, bytes.NewReader(data))
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("S3 put status %d", res.StatusCode)
	}
	return p.Task.ID
}

// Uploads that arrive together are done once their photos are in the album,
// also when their wallpapers come later.
func TestUploadsDoneWhileWallpapersWait(t *testing.T) {
	fake := newFakeS3(t, "family")
	fake.delay = 200 * time.Millisecond
	a := newUploadTestApp(t, fake)
	var ids []string
	for i, rel := range []string{"批次/1.jpg", "批次/2.jpg", "批次/3.jpg"} {
		ids = append(ids, a.putS3(t, rel, uploadTestJPEG(t, color.RGBA{uint8(60 * i), 100, 100, 255})))
	}
	// Confirm all three at once, as the browser does with parallel uploads.
	var wg sync.WaitGroup
	codes := make([]int, len(ids))
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, a.server.URL+"/api/uploads/"+id+"/complete", strings.NewReader("{}"))
			req.AddCookie(a.cookie)
			req.Header.Set("Content-Type", "application/json")
			if res, err := http.DefaultClient.Do(req); err == nil {
				codes[i] = res.StatusCode
				res.Body.Close()
			}
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("complete %s answered %d", ids[i], code)
		}
	}
	for _, id := range ids {
		if task := a.wait(t, id); task.Phase != "done" {
			t.Fatalf("upload %s: %s %s", id, task.Phase, task.Message)
		}
	}
	wallpapersDone(t, a.store, a.scanner.photos.thumbs, a.scanner, "批次/1.jpg", "批次/2.jpg", "批次/3.jpg")
}

// A full backlog makes the wallpapers at once: here one kept original fits.
func TestWallpaperBacklogFullMakesThemAtOnce(t *testing.T) {
	logs := captureLogs(t)
	f, st, th, sc := s3Harness(t, 1, nil)
	f.delay = 200 * time.Millisecond
	h := testHub(t, sc)
	keys := []string{"a.jpg", "b.jpg", "c.jpg"}
	var biggest int64
	for i, key := range keys {
		b := fixtureJPEG(color.RGBA{uint8(60 * i), 20, 30, 255})
		biggest = max(biggest, int64(len(b)))
		f.put(key, b)
	}
	sc.photos.laterLimit = biggest
	for _, key := range keys {
		deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", key))
	}
	h.wg.Wait()
	wallpapersDone(t, st, th, sc, keys...)
	putOff, atOnce := 0, 0
	for _, l := range logs() {
		switch {
		case l["msg"] != "storage event":
		case l["wallpapers"] == "later":
			putOff++
		case l["wallpaper_ms"] != nil:
			atOnce++
		}
	}
	if putOff != 1 || atOnce != 2 {
		t.Fatalf("want 1 photo put off and 2 made at once, got %d and %d", putOff, atOnce)
	}
}

// Put-off wallpapers wait while a photo is being read, and leave one
// generation slot for the next photo.
func TestWallpapersLaterWaitForIdleSlots(t *testing.T) {
	spool, generation := newSlotLimits(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := spool.Acquire(ctx, 1); err != nil { // a photo being read
		t.Fatal(err)
	}
	started := make(chan struct{}, 4)
	for i := 0; i < 4; i++ {
		go func() {
			if generation.acquireLater(ctx) == nil {
				started <- struct{}{}
			}
		}()
	}
	select {
	case <-started:
		t.Fatal("put-off wallpapers started while a photo was being read")
	case <-time.After(100 * time.Millisecond):
	}
	spool.Release(1)
	for i := 0; i < 3; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 3 put-off wallpapers started once idle", i)
		}
	}
	select {
	case <-started:
		t.Fatal("put-off wallpapers took the last generation slot")
	case <-time.After(100 * time.Millisecond):
	}
	if err := generation.Acquire(ctx, 1); err != nil {
		t.Fatal("no generation slot left for the next photo")
	}
}

// Originals kept by an earlier run are removed at start; thumbnails stay.
func TestStartClearsKeptOriginals(t *testing.T) {
	th := newThumbCache(t.TempDir(), t.TempDir(), newMemSource(map[string][]byte{}), 1)
	kept, thumb := filepath.Join(th.dir, ".source-123"), filepath.Join(th.dir, "1-abc.jpg")
	for _, f := range []string{kept, thumb} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	th.clearSpool()
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("kept original still there: %v", err)
	}
	if _, err := os.Stat(thumb); err != nil {
		t.Fatalf("thumbnail removed: %v", err)
	}
}

// A deleted photo's ID can come back for another file with the same content
// (same version); the job queued for the old file does not cover the new one.
func TestQueuedWallpapersKnowTheirFile(t *testing.T) {
	_, _, _, sc := s3Harness(t, 1, nil)
	p := sc.photos
	gone := photo{ID: 1, SourceKey: storageKeyPrefix(1) + "a.jpg", SourceVersion: "v1"}
	next := photo{ID: 1, SourceKey: storageKeyPrefix(1) + "c.jpg", SourceVersion: "v1"}
	p.queued[queuedOf(gone)]++
	if !p.isQueued(gone) || p.isQueued(next) {
		t.Fatalf("queued: %v for the old file, %v for the new one", p.isQueued(gone), p.isQueued(next))
	}
}
