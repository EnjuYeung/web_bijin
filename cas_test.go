package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gen2brain/webp"
)

func casTestImage(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 16, 12))
	img.SetNRGBA(5, 5, color.NRGBA{R: 78, G: 52, B: 177, A: 220})
	if err := webp.Encode(&out, img, thumbOptions); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestCASSharedBytesKeepSeparatePublicAndPrivatePermissions(t *testing.T) {
	st, _, th, _ := fixSetup(t)
	data := casTestImage(t)
	original := photo{RelPath: "private.png", Size: 42, Width: 16, Height: 12, SourceVersion: "fixture"}
	var d derivative
	if err := th.files.publish(data, 16, 12, func(object derivative) error {
		d = object
		id, err := st.savePhoto(original, "", &object)
		original.ID = id
		return err
	}); err != nil {
		t.Fatal(err)
	}
	public := original
	public.RelPath = "public.png"
	public.ID, _ = st.upsert(public)
	if err := th.files.publish(data, 16, 12, func(object derivative) error {
		return st.bindWallpaper(public, madeWallpaper{profile: "desktop-3840", orientation: "landscape", color: "#00abcc"}, object)
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM objects").Scan(&count); err != nil || count != 1 {
		t.Fatalf("objects %d, %v", count, err)
	}
	if _, err := st.wallpaperByHash(d.sha); err != nil {
		t.Fatal(err)
	}
	if err := st.deleteByID(public.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.wallpaperByHash(d.sha); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("private reference authorized public access: %v", err)
	}
	if !th.files.ready(d) {
		t.Fatal("removing public reference removed private bytes")
	}
	if err := st.deleteByID(original.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if n, err := th.files.collect(context.Background(), st, now, false); err != nil || n != 0 {
		t.Fatalf("inside retention: %d %v", n, err)
	}
	if err := th.files.publish(data, 16, 12, func(object derivative) error {
		_, err := st.savePhoto(original, "", &object)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := th.files.collect(context.Background(), st, now.Add(25*time.Hour), false); err != nil || n != 0 {
		t.Fatalf("rebound object collected: %d %v", n, err)
	}
	p, _, _ := st.getBySourceKey(original.RelPath)
	if err := st.deleteByID(p.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := th.files.collect(context.Background(), st, now.Add(25*time.Hour), true); err != nil || n != 1 || !th.files.ready(d) {
		t.Fatalf("dry run %d %v", n, err)
	}
	if n, err := th.files.collect(context.Background(), st, now.Add(25*time.Hour), false); err != nil || n != 1 || th.files.ready(d) {
		t.Fatalf("collection %d %v", n, err)
	}
}

func TestCASFailedPublicationLeavesOnlyProtectedOrphan(t *testing.T) {
	st, _, th, _ := fixSetup(t)
	data := casTestImage(t)
	ctx := context.Background()
	var d derivative
	reject := errors.New("fixture failed database transaction")
	if err := th.files.publish(data, 16, 12, func(object derivative) error {
		d = object
		return reject
	}); !errors.Is(err, reject) {
		t.Fatal(err)
	}
	if _, err := st.derivativeByHash(d.sha, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("uncommitted object reachable: %v", err)
	}
	now := time.Now()
	if n, err := th.files.collect(ctx, st, now, false); err != nil || n != 0 {
		t.Fatalf("discovery %d %v", n, err)
	}
	if n, err := th.files.collect(ctx, st, now.Add(23*time.Hour), false); err != nil || n != 0 {
		t.Fatalf("grace %d %v", n, err)
	}
	if n, err := th.files.collect(ctx, st, now.Add(25*time.Hour), false); err != nil || n != 1 {
		t.Fatalf("expired orphan %d %v", n, err)
	}
	if _, err := os.Stat(th.files.path(d.sha)); !os.IsNotExist(err) {
		t.Fatal("orphan file survived GC")
	}
}

func TestCASReplacesDamagedBytesBeforeRebinding(t *testing.T) {
	files := newDerivativeFiles(t.TempDir())
	data := casTestImage(t)
	var stored derivative
	bind := func(d derivative) error { stored = d; return nil }
	if err := files.publish(data, 16, 12, bind); err != nil {
		t.Fatal(err)
	}
	target := files.path(stored.sha)
	if err := os.WriteFile(target, bytes.Repeat([]byte{7}, len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := files.publish(data, 16, 12, bind); err != nil {
		t.Fatal(err)
	}
	if value, err := os.ReadFile(target); err != nil || !bytes.Equal(value, data) {
		t.Fatalf("incorrect bytes at hash: %v", err)
	}
	if names, err := filepath.Glob(filepath.Join(files.temporary, "*")); err != nil || len(names) != 0 {
		t.Fatal("temporary derivative leaked", err)
	}
}

// One run covers the whole backlog, and a dry run says what it would delete.
func TestCASCollectsTheWholeBacklog(t *testing.T) {
	st, _, th, sc := fixSetup(t)
	ctx := context.Background()
	sc.run(ctx)
	p, _, _ := st.getBySourceKey("a.jpg")
	used, err := st.currentThumb(p.ID, p.SourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old, recent := now.Add(-derivativeRetention-time.Hour), now.Add(-derivativeRetention+time.Hour)
	const indexed, orphans = 1100, 700
	plant := func(i int, at time.Time) {
		t.Helper()
		path := th.files.path(fmt.Sprintf("%064x", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte{1}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range indexed + 1 {
		at := old
		if i == indexed {
			at = recent
		}
		plant(i, at)
		if _, err := tx.Exec("INSERT INTO objects VALUES (?,'image/webp',10,10,1,1,?)", fmt.Sprintf("%064x", i), at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	// A photo still uses this one, whatever its own mark says.
	if _, err := tx.Exec("UPDATE objects SET unreferenced_at=1 WHERE sha256=?", used.sha); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := range orphans {
		plant(1<<20+i, old)
	}
	// Files nothing has recorded are noted first and deleted a retention period
	// after that.
	if n, err := th.files.collect(ctx, st, old, false); err != nil || n != 0 {
		t.Fatalf("noting orphans deleted %d files, %v", n, err)
	}
	plant(1<<21, now)
	for _, dryRun := range []bool{true, true, false} {
		if n, err := th.files.collect(ctx, st, now, dryRun); err != nil || n != indexed+orphans {
			t.Fatalf("dry run %v: %d of %d files, %v", dryRun, n, indexed+orphans, err)
		}
	}
	if n, err := th.files.collect(ctx, st, now, false); err != nil || n != 0 {
		t.Fatalf("second run found %d more, %v", n, err)
	}
	var left int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM objects").Scan(&left); err != nil || left != 2 {
		t.Fatalf("%d objects left, %v", left, err)
	}
	if !th.files.ready(used) {
		t.Fatal("a thumbnail in use was deleted")
	}
	for _, i := range []int{indexed, 1 << 21} {
		if _, err := os.Stat(th.files.path(fmt.Sprintf("%064x", i))); err != nil {
			t.Fatalf("a file inside the retention period is gone: %v", err)
		}
	}
}
