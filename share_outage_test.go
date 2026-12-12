package main

import (
	"context"
	"fmt"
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
