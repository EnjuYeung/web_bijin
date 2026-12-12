package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A copy request that read the old original must not end the permit opened
// for the new one after a same-name swap (DECISIONS.md: an older generation
// cannot revoke a newer permit).
func TestStaleShareRequestKeepsNewerShare(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	p := h.photo(t, "a.jpg")
	before := shareState(t, h.srv, h.cookie, p.ID)
	controlled := &shareControlledSource{localPhotoSource: &localPhotoSource{root: h.root}}
	h.sources.local = controlled
	started := make(chan struct{})
	resume := make(chan struct{})
	finished := make(chan int, 1)
	controlled.hook = func() {
		close(started)
		select {
		case <-resume:
		case <-time.After(10 * time.Second):
			t.Error("stale request was not released")
		}
	}
	go func() {
		res, _ := shareRequest(t, h.srv, h.cookie, "POST", fmt.Sprintf("/api/photos/%d/share", p.ID), map[string]any{"version": before.Version, "generation": before.Generation}, nil)
		finished <- res.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	controlled.mu.Lock()
	controlled.hook = nil
	controlled.mu.Unlock()
	if err := os.WriteFile(filepath.Join(h.root, "a.jpg"), tinyJPEG(120, 70), 0o644); err != nil {
		close(resume)
		t.Fatal(err)
	}
	h.sc.run(context.Background())
	fresh := h.share(t, "a.jpg")
	check, _ := shareRequest(t, h.srv, nil, "GET", fresh.Path, nil, nil)
	close(resume)
	oldStatus := <-finished
	after, body := shareRequest(t, h.srv, nil, "GET", fresh.Path, nil, nil)
	if check.StatusCode != 200 || oldStatus != 409 || after.StatusCode != 200 {
		t.Fatalf("new link before=%d, stale POST=%d, new link after=%d", check.StatusCode, oldStatus, after.StatusCode)
	}
	if want, _ := os.ReadFile(filepath.Join(h.root, "a.jpg")); string(body) != string(want) {
		t.Fatal("new link does not serve the new original")
	}
}

// A missing bucket answers every HEAD with 404. That is a storage fault: the
// photo stays indexed, its link answers 503 meanwhile and works again after.
func TestBucketOutageKeepsPhotoAndShare(t *testing.T) {
	f, st, th, sc := s3Harness(t, 2, nil)
	f.put("a.jpg", tinyJPEG(32, 24))
	key := storageKeyPrefix(1) + "a.jpg"
	if r := sc.photos.SyncKey(context.Background(), key); r.Err != nil {
		t.Fatal(r.Err)
	}
	srv := httptest.NewServer(newRouter(st, sc, th, sc.sources, "Asia/Shanghai", testGate()))
	defer srv.Close()
	cookie := loginCookie(t, srv, "juen", "secret")
	p, ok, err := st.getBySourceKey(key)
	if err != nil || !ok {
		t.Fatal("fixture")
	}
	link := shareChange(t, srv, cookie, p.ID, shareState(t, srv, cookie, p.ID), false)

	bucket := f.bucket
	f.bucket = "unavailable"
	_, statErr := sc.sources.Stat(context.Background(), key)
	outage, _ := shareRequest(t, srv, nil, "GET", link.Path, nil, nil)
	result := sc.photos.SyncKey(context.Background(), key)
	f.bucket = bucket
	_, indexed, _ := st.getBySourceKey(key)
	recovered, _ := shareRequest(t, srv, nil, "GET", link.Path, nil, nil)

	if isNotFound(statErr) {
		t.Errorf("missing bucket reported as missing object: %v", statErr)
	}
	if outage.StatusCode != 503 {
		t.Errorf("link during outage = %d, want 503", outage.StatusCode)
	}
	if result.Missing || !result.Retryable || !indexed {
		t.Errorf("sync during outage: missing=%v retryable=%v indexed=%v", result.Missing, result.Retryable, indexed)
	}
	if recovered.StatusCode != 200 {
		t.Errorf("link after outage = %d, want 200", recovered.StatusCode)
	}
}

// A real deletion still ends the permit at once and removes the photo.
func TestDeletedObjectEndsShare(t *testing.T) {
	f, st, th, sc := s3Harness(t, 2, nil)
	f.put("a.jpg", tinyJPEG(32, 24))
	key := storageKeyPrefix(1) + "a.jpg"
	if r := sc.photos.SyncKey(context.Background(), key); r.Err != nil {
		t.Fatal(r.Err)
	}
	srv := httptest.NewServer(newRouter(st, sc, th, sc.sources, "Asia/Shanghai", testGate()))
	defer srv.Close()
	cookie := loginCookie(t, srv, "juen", "secret")
	p, _, _ := st.getBySourceKey(key)
	link := shareChange(t, srv, cookie, p.ID, shareState(t, srv, cookie, p.ID), false)
	// A longer key with this one as prefix must not count as the object.
	f.put("a.jpg.bak", tinyJPEG(8, 8))
	f.del("a.jpg")

	gone, _ := shareRequest(t, srv, nil, "GET", link.Path, nil, nil)
	result := sc.photos.SyncKey(context.Background(), key)
	_, indexed, _ := st.getBySourceKey(key)
	if gone.StatusCode != 404 || !result.Missing || indexed {
		t.Fatalf("after delete: link=%d missing=%v indexed=%v", gone.StatusCode, result.Missing, indexed)
	}
}

// An unmounted photo folder is not a deleted photo either.
func TestMissingPhotoFolderKeepsPhoto(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	link := h.share(t, "a.jpg")
	away := h.root + ".away"
	if err := os.Rename(h.root, away); err != nil {
		t.Fatal(err)
	}
	outage, _ := shareRequest(t, h.srv, nil, "GET", link.Path, nil, nil)
	result := h.sc.photos.SyncKey(context.Background(), "a.jpg")
	if err := os.Rename(away, h.root); err != nil {
		t.Fatal(err)
	}
	_, indexed, _ := h.st.getBySourceKey("a.jpg")
	back, _ := shareRequest(t, h.srv, nil, "GET", link.Path, nil, nil)
	if outage.StatusCode != 503 || result.Missing || !result.Retryable || !indexed || back.StatusCode != 200 {
		t.Fatalf("folder away: link=%d missing=%v retryable=%v indexed=%v; back: link=%d",
			outage.StatusCode, result.Missing, result.Retryable, indexed, back.StatusCode)
	}
}
