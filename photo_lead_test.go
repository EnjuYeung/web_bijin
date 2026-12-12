package main

import (
	"encoding/json"
	"fmt"
	"testing"
)

// An opened 大图地址 leads the first page in one request, only within the
// same view; later pages and other views are unchanged.
func TestOpenedPhotoLeadsFirstPage(t *testing.T) {
	files := map[string][]byte{"y/other.jpg": tinyJPEG(16, 12)}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("x/%02d.jpg", i)] = tinyJPEG(16, 12)
	}
	h := newShareHarness(t, files)
	list := func(query string) []int64 {
		t.Helper()
		res, raw := shareRequest(t, h.srv, h.cookie, "GET", "/api/photos?"+query, nil, nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", query, res.StatusCode, raw)
		}
		var page struct {
			Photos []struct{ ID int64 } `json:"photos"`
			Next   *string              `json:"next"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		ids := make([]int64, len(page.Photos))
		seen := map[int64]bool{}
		for i, p := range page.Photos {
			if seen[p.ID] {
				t.Fatalf("%s: photo %d twice on one page", query, p.ID)
			}
			seen[p.ID] = true
			ids[i] = p.ID
		}
		return ids
	}
	base := list("limit=5&seed=7")
	var target int64
	for key := range files {
		if p := h.photo(t, key); key != "y/other.jpg" && !contains(base, p.ID) {
			target = p.ID
			break
		}
	}
	other := h.photo(t, "y/other.jpg").ID

	if got := list(fmt.Sprintf("limit=5&seed=7&first=%d", target)); got[0] != target {
		t.Fatalf("first page %v does not lead with %d", got, target)
	}
	if got := list(fmt.Sprintf("limit=5&seed=7&first=%d", base[2])); got[0] != base[2] || len(got) != 5 {
		t.Fatalf("photo already on the page should move to the front once: %v", got)
	}
	if got := list(fmt.Sprintf("limit=5&seed=7&album=x&first=%d", other)); contains(got, other) {
		t.Fatalf("photo from another album leads the album view: %v", got)
	}
	if got := list(fmt.Sprintf("limit=5&seed=7&shared=1&first=%d", target)); contains(got, target) {
		t.Fatalf("unshared photo leads the shared view: %v", got)
	}
	if got := list("limit=5&seed=7&first=999999"); len(got) != 5 || contains(got, 999999) {
		t.Fatalf("unknown photo changed the page: %v", got)
	}
}

func contains(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}
