package main

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// serviceStats totals what the image service did since the process started.
// Reads of the object storage for a share visitor are kept apart from those
// for indexing and management. The browser reads originals from the storage
// itself, so a counted 302 means an address was issued, not a finished download.
type serviceStats struct {
	mu     sync.Mutex
	totals serviceTotals
}

type serviceTotals struct {
	Since time.Time `json:"since"`
	// Responses counts answers per entrance and status code.
	Responses    map[string]map[string]int64 `json:"responses"`
	SignFailures int64                       `json:"signFailures"`
	Visitors     storageTotals               `json:"visitors"`
	Ingest       storageTotals               `json:"ingest"`
	// Missing counts requests that met an unreadable thumbnail or wallpaper.
	Missing         int64 `json:"missing"`
	Collected       int64 `json:"collected"`
	CollectFailures int64 `json:"collectFailures"`
}

type storageTotals struct {
	Heads    int64 `json:"heads"`
	HeadMS   int64 `json:"headMs"`
	Gets     int64 `json:"gets"`
	GetBytes int64 `json:"getBytes"`
}

var service = &serviceStats{totals: serviceTotals{Since: time.Now(), Responses: map[string]map[string]int64{}}}

func (s *serviceStats) add(change func(*serviceTotals)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.totals)
}

func (s *serviceStats) snapshot() serviceTotals {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.totals
	out.Responses = make(map[string]map[string]int64, len(s.totals.Responses))
	for entrance, codes := range s.totals.Responses {
		out.Responses[entrance] = maps.Clone(codes)
	}
	return out
}

func (s *serviceStats) log(pool slotUse) {
	t := s.snapshot()
	slog.Info("service totals", "since", t.Since.Format(time.RFC3339), "responses", t.Responses, "sign_failures", t.SignFailures,
		"visitor_heads", t.Visitors.Heads, "visitor_head_ms", t.Visitors.HeadMS, "ingest_heads", t.Ingest.Heads, "ingest_head_ms", t.Ingest.HeadMS,
		"ingest_gets", t.Ingest.Gets, "ingest_bytes", t.Ingest.GetBytes, "missing", t.Missing,
		"collected", t.Collected, "collect_failures", t.CollectFailures, "pool_busy", pool.Busy, "pool_waiting", pool.Waiting)
}

// imageEntrance names the routes that hand out images; other paths are "".
func imageEntrance(path string) string {
	for _, e := range [...]struct{ prefix, name string }{{"/thumb/", "thumb"}, {"/original/", "original"}, {"/i/", "share"},
		{"/media/", "media"}, {"/v1/backgrounds/random", "random"}, {"/api/login-bg", "loginBackground"}} {
		if strings.HasPrefix(path, e.prefix) {
			return e.name
		}
	}
	return ""
}

func (s *serviceStats) responded(path string, code int) {
	entrance := imageEntrance(path)
	if entrance == "" {
		return
	}
	s.add(func(t *serviceTotals) {
		if t.Responses[entrance] == nil {
			t.Responses[entrance] = map[string]int64{}
		}
		t.Responses[entrance][strconv.Itoa(code)]++
	})
}

type visitorKey struct{}

// forVisitor marks storage requests made to answer someone holding a share link.
func forVisitor(ctx context.Context) context.Context {
	return context.WithValue(ctx, visitorKey{}, true)
}

// stored counts one request sent to the object storage. Listings and region
// checks are left out.
func (s *serviceStats) stored(r *http.Request, res *http.Response, took time.Duration) {
	head, get := r.Method == http.MethodHead, isObjectGet(r)
	if !head && !get {
		return
	}
	s.add(func(t *serviceTotals) {
		c := &t.Ingest
		if r.Context().Value(visitorKey{}) != nil {
			c = &t.Visitors
		}
		if head {
			c.Heads++
			c.HeadMS += took.Milliseconds()
			return
		}
		c.Gets++
		if res != nil && res.StatusCode < 300 && res.ContentLength > 0 {
			c.GetBytes += res.ContentLength
		}
	})
}

// isObjectGet tells a read of an object from the other GETs of the S3 API.
func isObjectGet(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	q := r.URL.Query()
	return len(q) == 0 || (len(q) == 1 && q.Has("versionId"))
}

// slotUse is how busy the shared work pool is right now.
type slotUse struct {
	Workers int `json:"workers"`
	Busy    int `json:"busy"`
	Waiting int `json:"waiting"`
}

func (l *slotLimit) use() slotUse {
	s := l.state
	s.mu.Lock()
	defer s.mu.Unlock()
	busy := min(s.workers, s.passes+s.later)
	return slotUse{Workers: s.workers, Busy: busy, Waiting: max(0, s.passes-s.workers) + s.waiting}
}
