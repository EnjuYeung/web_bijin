package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// Reads for a share visitor and reads for indexing are counted apart: a
// visitor must cost one HEAD and never an original.
func TestServiceTotalsKeepVisitorReadsApart(t *testing.T) {
	h := newShareHarness(t, map[string][]byte{"a.jpg": tinyJPEG(32, 24)})
	p := h.photo(t, "a.jpg")
	link := h.share(t, "a.jpg")
	before := service.snapshot()
	for range 3 {
		if res, _ := shareEntry(t, h.srv, nil, "GET", link.Path, nil, nil); res.StatusCode != http.StatusFound {
			t.Fatalf("share %d", res.StatusCode)
		}
	}
	if res, _ := shareEntry(t, h.srv, h.cookie, "GET", fmt.Sprintf("/original/%d", p.ID), nil, nil); res.StatusCode != http.StatusFound {
		t.Fatalf("original %d", res.StatusCode)
	}
	if res, _ := shareEntry(t, h.srv, nil, "GET", "/i/unknown.jpg", nil, nil); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown share %d", res.StatusCode)
	}
	after := service.snapshot()
	if got := after.Visitors.Heads - before.Visitors.Heads; got != 3 {
		t.Fatalf("visitor HEADs %d", got)
	}
	if after.Visitors.Gets != before.Visitors.Gets || after.Ingest != before.Ingest {
		t.Fatalf("a visit read originals: %+v, was %+v", after, before)
	}
	for entrance, want := range map[string]map[string]int64{"share": {"302": 3, "404": 1}, "original": {"302": 1}} {
		for code, n := range want {
			if got := after.Responses[entrance][code] - before.Responses[entrance][code]; got != n {
				t.Fatalf("%s %s counted %d, want %d", entrance, code, got, n)
			}
		}
	}

	_, raw := shareEntry(t, h.srv, h.cookie, "GET", "/api/settings", nil, nil)
	var settings struct {
		Service serviceTotals `json:"service"`
		Pool    slotUse       `json:"pool"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Service.Since.IsZero() || settings.Service.Responses["share"]["302"] < 3 || settings.Pool.Workers < 1 || settings.Pool.Busy != 0 {
		t.Fatalf("settings totals %+v %+v", settings.Service, settings.Pool)
	}
}

func TestServiceTotalsCountIndexingReads(t *testing.T) {
	before := service.snapshot()
	data := tinyJPEG(32, 24)
	newShareHarness(t, map[string][]byte{"a.jpg": data})
	after := service.snapshot()
	if got := after.Ingest.Gets - before.Ingest.Gets; got != 1 {
		t.Fatalf("original GETs %d", got)
	}
	if got := after.Ingest.GetBytes - before.Ingest.GetBytes; got != int64(len(data)) {
		t.Fatalf("original bytes %d, want %d", got, len(data))
	}
	if after.Visitors != before.Visitors {
		t.Fatal("indexing counted as a visit")
	}
}
