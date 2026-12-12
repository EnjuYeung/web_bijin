package main

import (
	"bytes"
	"encoding/json"
	"image/color"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// eventLines returns the "storage event" log lines per path, in order.
func eventLines(t *testing.T, buf *bytes.Buffer) map[string][]map[string]any {
	t.Helper()
	out := map[string][]map[string]any{}
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line %q: %v", raw, err)
		}
		if line["msg"] == "storage event" {
			path, _ := line["path"].(string)
			out[path] = append(out[path], line)
		}
	}
	return out
}

func number(t *testing.T, line map[string]any, key string) int64 {
	t.Helper()
	v, ok := line[key].(float64)
	if !ok {
		t.Fatalf("%q missing from %v", key, line)
	}
	return int64(v)
}

func sentToFake(f *fakeS3, method, key string) int {
	n := 0
	for _, r := range f.log() {
		if strings.HasPrefix(r, method+" /jan/"+key+"?") {
			n++
		}
	}
	return n
}

// Each storage event logs where its time went (#10): the waits for slots,
// the storage requests actually sent and when the photo reached the album
// and its wallpapers, counted from the notification.
func TestStorageEventLogsWhereTimeWent(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	const read = 60 * time.Millisecond
	f, _, _, sc := s3Harness(t, 1, nil) // one slot: the second photo has to wait
	// Wallpapers in the same pass here; wallpaper_later_test.go covers the
	// ones put off while other photos wait.
	sc.photos.laterLimit = 0
	f.delay = read
	h := testHub(t, sc)
	f.put("a.jpg", fixtureJPEG(color.RGBA{10, 20, 30, 255}))
	f.put("b.jpg", fixtureJPEG(color.RGBA{30, 20, 10, 255}))
	for _, key := range []string{"a.jpg", "a.jpg", "b.jpg"} {
		deliver(t, h, testEventToken, eventBody("s3:ObjectCreated:Put", key))
	}
	h.wg.Wait()
	lines := eventLines(t, &buf)
	if len(lines["a.jpg"]) != 2 || len(lines["b.jpg"]) != 1 {
		t.Fatalf("want two passes for a.jpg (the second folded) and one for b.jpg: %v", lines)
	}

	var waited int64
	for _, key := range []string{"a.jpg", "b.jpg"} {
		var heads, gets int64
		for _, l := range lines[key] {
			heads += number(t, l, "head")
			gets += number(t, l, "get")
			waited = max(waited, number(t, l, "wait_ms"))
		}
		if heads != int64(sentToFake(f, "HEAD", key)) || gets != int64(sentToFake(f, "GET", key)) || gets != 1 {
			t.Fatalf("%s: logged %d HEAD / %d GET, storage saw %d / %d", key, heads, gets, sentToFake(f, "HEAD", key), sentToFake(f, "GET", key))
		}
		first := lines[key][0]
		total, album, wall := number(t, first, "delay_ms")+number(t, first, "ms"), number(t, first, "album_ms"), number(t, first, "wallpaper_ms")
		if number(t, first, "remote_ms") < read.Milliseconds() || album > wall || wall > total+1 {
			t.Fatalf("%s: remote_ms should cover the slow read and album <= wallpapers <= total: %v", key, first)
		}
	}
	if waited < read.Milliseconds() {
		t.Fatalf("with one slot a photo should wait at least one read (%v), longest wait %d ms", read, waited)
	}
	// The folded pass starts after the first one and finds the photo complete:
	// one metadata check, no read, the album already had it.
	again := lines["a.jpg"][1]
	if number(t, again, "delay_ms") < read.Milliseconds() || number(t, again, "get") != 0 || number(t, again, "head") != 1 ||
		again["album_ms"] != nil || again["wallpaper_ms"] != nil {
		t.Fatalf("folded pass: %v", again)
	}

	// A removal leaves the album after one HEAD and the listing that confirms it.
	buf.Reset()
	f.del("a.jpg")
	deliver(t, h, testEventToken, eventBody("s3:ObjectRemoved:Delete", "a.jpg"))
	h.wg.Wait()
	gone := eventLines(t, &buf)["a.jpg"]
	if len(gone) != 1 || number(t, gone[0], "head") != 1 || number(t, gone[0], "get") != 0 || number(t, gone[0], "other") != 1 ||
		gone[0]["album_ms"] == nil || gone[0]["wallpaper_ms"] != nil {
		t.Fatalf("removal: %v", gone)
	}
}
