package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// corsProxy puts a storage's cross-origin rules in front of f: allow names the
// origin to answer with (empty refuses), headers replaces single headers.
func corsProxy(t *testing.T, f *fakeS3, allow func(origin string) string, headers map[string]string) s3Config {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		answer := httptest.NewRecorder()
		f.serve(answer, r)
		for name, values := range answer.Header() {
			w.Header()[name] = values
		}
		w.Header().Del("Access-Control-Allow-Origin")
		if allowed := allow(origin); origin != "" && allowed != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowed)
		}
		for name, value := range headers {
			if w.Header().Get(name) != "" {
				w.Header().Set(name, value)
			}
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	}))
	t.Cleanup(proxy.Close)
	c := f.config()
	c.Endpoint = proxy.URL
	return c
}

func onlyOrigins(origins ...string) func(string) string {
	return func(origin string) string {
		for _, o := range origins {
			if o == origin {
				return o
			}
		}
		return ""
	}
}

func TestBrowserAccessCheckAsksAsOtherWebsitesToo(t *testing.T) {
	const gallery = "http://gallery.example"
	anyone := func(string) string { return "*" }
	expose, methods, allowed := "Access-Control-Expose-Headers", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"
	for name, c := range map[string]struct {
		allow   func(string) string
		headers map[string]string
		empty   bool
		want    error
	}{
		"anyone":                        {allow: anyone},
		"anyone, empty bucket":          {allow: anyone, empty: true},
		"every origin by name":          {allow: func(origin string) string { return origin }},
		"headers by wildcard":           {allow: anyone, headers: map[string]string{expose: "*", methods: "*", allowed: "*"}},
		"the album only":                {allow: onlyOrigins(gallery), want: errOutsideAccess},
		"the album only, empty bucket":  {allow: onlyOrigins(gallery), empty: true, want: errOutsideAccess},
		"not after a redirect":          {allow: onlyOrigins(gallery, "https://bijin-check.invalid"), want: errOutsideAccess},
		"only after a redirect":         {allow: onlyOrigins(gallery, "null"), want: errOutsideAccess},
		"not the album":                 {allow: onlyOrigins("null", "https://bijin-check.invalid"), want: errBrowserAccess},
		"no one":                        {allow: onlyOrigins(), want: errBrowserAccess},
		"ETag not readable":             {allow: anyone, headers: map[string]string{expose: "Content-Range"}, want: errBrowserAccess},
		"Content-Range not readable":    {allow: anyone, headers: map[string]string{expose: "ETag"}, want: errBrowserAccess},
		"HEAD not allowed":              {allow: anyone, headers: map[string]string{methods: "GET, PUT"}, want: errBrowserAccess},
		"Range not allowed":             {allow: anyone, headers: map[string]string{allowed: "If-None-Match"}, want: errBrowserAccess},
		"condition headers not allowed": {allow: anyone, headers: map[string]string{allowed: "Range"}, want: errBrowserAccess},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeS3(t, "jan")
			if !c.empty {
				f.put("a.jpg", tinyJPEG(30, 20))
			}
			src, err := newS3PhotoSource(corsProxy(t, f, c.allow, c.headers))
			if err != nil {
				t.Fatal(err)
			}
			if err := src.checkBrowserAccess(context.Background(), gallery); !errors.Is(err, c.want) {
				t.Fatalf("check says %v, want %v", err, c.want)
			}
		})
	}
}

func TestStorageOnlyTheAlbumCanReadIsRefused(t *testing.T) {
	h := newSettingsHarness(t)
	f := newFakeS3(t, "photos")
	f.put("a.jpg", tinyJPEG(30, 20))
	save := func(allow func(string) string) (int, string) {
		c := corsProxy(t, f, allow, nil)
		code, out := h.send(t, "POST", "/api/storages", map[string]any{"name": "x", "endpoint": c.Endpoint, "bucket": "photos", "accessKey": "test-ak",
			"secretKey": "test-sk", "region": "us-east-1", "addressing": "path"}, map[string]string{"Origin": h.srv.URL})
		message, _ := out["error"].(string)
		return code, message
	}
	if code, message := save(onlyOrigins(h.srv.URL)); code != http.StatusBadRequest || !strings.Contains(message, "其他网站") {
		t.Fatalf("album only: %d %q", code, message)
	}
	if code, message := save(onlyOrigins()); code != http.StatusBadRequest || !strings.Contains(message, "浏览器无法直连") {
		t.Fatalf("no one: %d %q", code, message)
	}
	if list, err := h.st.listStorages(); err != nil || len(list) != 0 {
		t.Fatalf("a refused storage was saved: %v", err)
	}
	if code, message := save(func(string) string { return "*" }); code != http.StatusCreated {
		t.Fatalf("anyone: %d %q", code, message)
	}
}
