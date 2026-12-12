package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Storage notifications arrive as RustFS / MinIO-style webhooks on a listener
// that only the storage can reach. Measured on RustFS 1.0: a failed delivery
// is retried every ~5 s, one that gets no answer is abandoned after ~30 s, and
// newer events wait behind it meanwhile. So a delivery is answered at once and
// the photo is synced in the background; the periodic scan reconciles anything
// lost on the way, such as events sent while this process was down.

// eventState is what the settings page shows about notifications.
type eventState struct {
	Enabled  bool      `json:"enabled"`
	Received int       `json:"received"`
	LastAt   time.Time `json:"lastAt"`
	LastErr  string    `json:"lastErr,omitempty"`
}

func (s *scanner) eventSnapshot() eventState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events
}

type eventHub struct {
	ctx     context.Context
	token   string
	scanner *scanner
	retry   time.Duration

	mu sync.Mutex
	// pending holds the keys being synced. A non-zero time is the first
	// notification that arrived meanwhile and needs one more pass.
	pending map[string]time.Time
	wg      sync.WaitGroup
}

func newEventHub(ctx context.Context, token string, sc *scanner) *eventHub {
	sc.mu.Lock()
	sc.events.Enabled = true
	sc.mu.Unlock()
	return &eventHub{ctx: ctx, token: token, scanner: sc, retry: 15 * time.Second, pending: map[string]time.Time{}}
}

func (h *eventHub) handler() http.Handler {
	mux := http.NewServeMux()
	// The sender health-checks the root of the endpoint's origin.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /s3-events", h.receive)
	return mux
}

type s3Notification struct {
	Records []struct {
		EventName string `json:"eventName"`
		S3        struct {
			Bucket struct {
				Name string `json:"name"`
			} `json:"bucket"`
			Object struct {
				Key string `json:"key"`
			} `json:"object"`
		} `json:"s3"`
	} `json:"Records"`
}

func (h *eventHub) receive(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var n s3Notification
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&n); err != nil {
		// Still answer 200: the sender would resend an unreadable body forever.
		slog.Warn("storage event unreadable", "err", err)
		h.setErr(err)
		w.WriteHeader(http.StatusOK)
		return
	}
	for _, rec := range n.Records {
		if !strings.HasPrefix(rec.EventName, "s3:ObjectCreated:") && !strings.HasPrefix(rec.EventName, "s3:ObjectRemoved:") {
			continue
		}
		// Keys are form-encoded: "+" is a space and "%2B" a plus.
		key, err := url.QueryUnescape(rec.S3.Object.Key)
		if err != nil {
			slog.Warn("storage event key", "key", rec.S3.Object.Key, "err", err)
			continue
		}
		for _, t := range h.scanner.sources.match(rec.S3.Bucket.Name, key) {
			h.schedule(t)
		}
	}
	h.scanner.mu.Lock()
	h.scanner.events.Received++
	h.scanner.events.LastAt = time.Now()
	h.scanner.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// schedule syncs one key in the background. Events for a key that is being
// synced fold into one more pass after the current one.
func (h *eventHub) schedule(t eventTarget) {
	noticed := time.Now()
	h.mu.Lock()
	if again, busy := h.pending[t.key]; busy {
		if again.IsZero() {
			h.pending[t.key] = noticed
		}
		h.mu.Unlock()
		return
	}
	h.pending[t.key] = time.Time{}
	h.mu.Unlock()
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		for {
			h.sync(t, noticed)
			h.mu.Lock()
			again := h.pending[t.key]
			if !again.IsZero() {
				h.pending[t.key] = time.Time{}
			} else {
				delete(h.pending, t.key)
			}
			h.mu.Unlock()
			if again.IsZero() {
				return
			}
			noticed = again
		}
	}()
}

// sync retries temporary failures twice before leaving them to the next scan.
// Each attempt logs where its time went, see syncTrace.
func (h *eventHub) sync(t eventTarget, noticed time.Time) {
	for attempt := 1; ; attempt++ {
		trace := &syncTrace{noticed: noticed, start: time.Now(), source: t.source}
		result := h.scanner.photos.SyncKey(withSyncTrace(h.ctx, trace), t.key)
		err := result.Err
		line := append([]any{"source", t.source, "path", t.rel}, trace.attrs()...)
		if result.WallpapersQueued {
			line = append(line, "wallpapers", "later")
		}
		switch {
		case err == nil:
			slog.Info("storage event", line...)
			h.setErr(nil)
			return
		case h.ctx.Err() != nil:
			return
		case !result.Retryable:
			// Recorded as unreadable; only a new version is tried again.
			slog.Warn("storage event", append(line, "err", err)...)
			return
		case attempt == 3:
			slog.Warn("storage event left for the next scan", append(line, "err", err)...)
			h.setErr(err)
			return
		}
		select {
		case <-time.After(h.retry):
		case <-h.ctx.Done():
			return
		}
	}
}

func (h *eventHub) setErr(err error) {
	h.scanner.mu.Lock()
	defer h.scanner.mu.Unlock()
	h.scanner.events.LastErr = ""
	if err != nil {
		h.scanner.events.LastErr = describeSourceError(err)
	}
}
