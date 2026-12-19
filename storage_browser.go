package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var errBrowserAccess = errors.New("storage browser access check failed")

// errOutsideAccess: the album itself can read originals, other websites cannot.
var errOutsideAccess = errors.New("storage refuses other websites")

// Other websites read shared originals. One that follows /i/ to the storage
// sends "Origin: null", because the request crossed two sites on its way; one
// that opens the storage address itself sends its own origin.
var outsideOrigins = []string{"null", "https://bijin-check.invalid"}

// checkBrowserAccess asks the storage what browsers will ask: from the album
// page, and from other websites showing a shared original.
func (s *s3PhotoSource) checkBrowserAccess(ctx context.Context, origin string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var key string
	found := errors.New("first image found")
	err := s.Walk(ctx, func(object sourceObject) error {
		key = object.RelPath
		return found
	})
	if err != nil && !errors.Is(err, found) {
		return err
	}
	empty := key == ""
	if empty {
		key = ".bijin-cors-check"
	}
	if origin == "" {
		origin = "null"
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		link, err := s.signOriginal(ctx, originalKey{rel: key, method: method}, "", sharedOriginal)
		if err != nil {
			return err
		}
		if strings.HasPrefix(origin, "https://") && !strings.HasPrefix(link, "https://") {
			return errBrowserAccess
		}
		for i, from := range append([]string{origin}, outsideOrigins...) {
			err := checkPreflight(ctx, link, method, from)
			if err == nil && !empty {
				err = checkCrossOriginRead(ctx, link, method, from)
			}
			if err != nil && i > 0 && ctx.Err() == nil {
				return errOutsideAccess
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// askAsBrowser sends one request and checks that a page at origin may see the
// answer.
func askAsBrowser(ctx context.Context, verb, target, origin string, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, verb, target, nil)
	if err != nil {
		return nil, errBrowserAccess
	}
	req.Header.Set("Origin", origin)
	for name, value := range header {
		req.Header.Set(name, value)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errBrowserAccess
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	allowed := resp.Header.Get("Access-Control-Allow-Origin")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (allowed != "*" && allowed != origin) {
		return nil, errBrowserAccess
	}
	return resp, nil
}

func checkPreflight(ctx context.Context, link, method, origin string) error {
	u, err := url.Parse(link)
	if err != nil {
		return err
	}
	u.RawQuery = ""
	resp, err := askAsBrowser(ctx, http.MethodOptions, u.String(), origin, map[string]string{
		"Access-Control-Request-Method": method, "Access-Control-Request-Headers": "Range, If-None-Match"})
	if err != nil {
		return err
	}
	// Browsers send GET and HEAD even when no method is named.
	if methods := resp.Header.Values("Access-Control-Allow-Methods"); len(methods) > 0 && !listsAll(methods, method) {
		return errBrowserAccess
	}
	if !listsAll(resp.Header.Values("Access-Control-Allow-Headers"), "Range", "If-None-Match") {
		return errBrowserAccess
	}
	return nil
}

func checkCrossOriginRead(ctx context.Context, link, method, origin string) error {
	header := map[string]string{}
	readable := []string{"ETag"}
	if method == http.MethodGet {
		header["Range"] = "bytes=0-0"
		readable = append(readable, "Content-Range")
	}
	resp, err := askAsBrowser(ctx, method, link, origin, header)
	if err != nil {
		return err
	}
	if method == http.MethodGet && resp.StatusCode != http.StatusPartialContent {
		return errBrowserAccess
	}
	// Scripts only see the headers the storage names.
	if !listsAll(resp.Header.Values("Access-Control-Expose-Headers"), readable...) {
		return errBrowserAccess
	}
	return nil
}

// listsAll is whether a comma-separated header names every value, or "*".
func listsAll(header []string, values ...string) bool {
	named := map[string]bool{}
	for _, item := range strings.Split(strings.ToLower(strings.Join(header, ",")), ",") {
		named[strings.TrimSpace(item)] = true
	}
	for _, value := range values {
		if !named["*"] && !named[strings.ToLower(value)] {
			return false
		}
	}
	return true
}
