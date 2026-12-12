package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// syncTrace notes where the time of one storage event went, for its log
// line. Only notifications carry one: scans and thumbnail requests run the
// same code without, and every method below is then a no-op.
type syncTrace struct {
	mu      sync.Mutex
	noticed time.Time // the notification this pass serves
	start   time.Time // this attempt
	source  string    // the storage, for wallpapers made later
	// wait is spent queueing for the photo's lock and for the spool and
	// generation slots, which scans and other events share.
	wait time.Duration
	// remote covers metadata checks and reading the original. The counts are
	// the HTTP requests actually sent, retries of the S3 client included;
	// other is mostly the listing that confirms a missing object.
	remote             time.Duration
	heads, gets, other int
	// album is when the photo entered or left the album, wallpapers when its
	// wallpapers were saved; zero when this attempt did neither.
	album, wallpapers time.Time
}

type syncTraceKey struct{}

func withSyncTrace(ctx context.Context, t *syncTrace) context.Context {
	return context.WithValue(ctx, syncTraceKey{}, t)
}

func traceOf(ctx context.Context) *syncTrace {
	t, _ := ctx.Value(syncTraceKey{}).(*syncTrace)
	return t
}

func (t *syncTrace) update(change func(*syncTrace)) {
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		change(t)
	}
}

func (t *syncTrace) waited(since time.Time) {
	t.update(func(t *syncTrace) { t.wait += time.Since(since) })
}

func (t *syncTrace) fetched(since time.Time) {
	t.update(func(t *syncTrace) { t.remote += time.Since(since) })
}

func (t *syncTrace) inAlbum() { t.update(func(t *syncTrace) { t.album = time.Now() }) }

func (t *syncTrace) wallpapersSaved() { t.update(func(t *syncTrace) { t.wallpapers = time.Now() }) }

func (t *syncTrace) sent(r *http.Request) {
	t.update(func(t *syncTrace) {
		switch {
		case r.Method == http.MethodHead:
			t.heads++
		case r.Method == http.MethodGet && (r.URL.RawQuery == "" || (r.URL.Query().Has("versionId") && len(r.URL.Query()) == 1)):
			t.gets++
		default:
			t.other++
		}
	})
}

// attrs is the timing part of the log line. ms is this attempt and delay_ms
// the time from the notification to its start (a pass folded behind another,
// or a retry); album_ms and wallpaper_ms count from the notification.
func (t *syncTrace) attrs() []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	out := []any{"ms", ms(time.Since(t.start)), "delay_ms", ms(t.start.Sub(t.noticed)), "wait_ms", ms(t.wait),
		"remote_ms", ms(t.remote), "head", t.heads, "get", t.gets, "other", t.other}
	if !t.album.IsZero() {
		out = append(out, "album_ms", ms(t.album.Sub(t.noticed)))
	}
	if !t.wallpapers.IsZero() {
		out = append(out, "wallpaper_ms", ms(t.wallpapers.Sub(t.noticed)))
	}
	return out
}

// countingTransport counts the S3 requests sent for a traced event.
type countingTransport struct{ http.RoundTripper }

func (c countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	traceOf(r.Context()).sent(r)
	return c.RoundTripper.RoundTrip(r)
}
