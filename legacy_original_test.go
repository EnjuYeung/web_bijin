package main

import (
	"context"
	"fmt"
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
