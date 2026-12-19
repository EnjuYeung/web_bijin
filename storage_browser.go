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
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		link, err := s.signOriginal(ctx, originalKey{rel: key, method: method}, "", sharedOriginal)
		if err != nil {
			return err
		}
		if strings.HasPrefix(origin, "https://") && !strings.HasPrefix(link, "https://") {
			return errBrowserAccess
		}
		for _, preflight := range []bool{true, false} {
			if empty && !preflight {
				continue
			}
			verb := method
			target := link
			if preflight {
				verb = http.MethodOptions
				u, err := url.Parse(link)
				if err != nil {
					return err
				}
				u.RawQuery = ""
				target = u.String()
			}
			req, err := http.NewRequestWithContext(ctx, verb, target, nil)
			if err != nil {
				return errBrowserAccess
			}
			req.Header.Set("Origin", origin)
			if preflight {
				req.Header.Set("Access-Control-Request-Method", method)
				req.Header.Set("Access-Control-Request-Headers", "Range, If-None-Match")
			} else if method == http.MethodGet {
				req.Header.Set("Range", "bytes=0-0")
			}
			resp, err := client.Do(req)
			if err != nil {
				return errBrowserAccess
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			cors := resp.Header.Get("Access-Control-Allow-Origin")
			if resp.StatusCode < 200 || resp.StatusCode >= 300 || (cors != "*" && cors != origin) {
				return errBrowserAccess
			}
			if !preflight && method == http.MethodGet && resp.StatusCode != http.StatusPartialContent {
				return errBrowserAccess
			}
			if preflight {
				allowed := strings.Map(func(r rune) rune {
					if r == ' ' || r == '\t' {
						return -1
					}
					return r
				}, strings.ToLower(resp.Header.Get("Access-Control-Allow-Headers")))
				if allowed != "*" && (!strings.Contains(","+allowed+",", ",range,") || !strings.Contains(","+allowed+",", ",if-none-match,")) {
					return errBrowserAccess
				}
			}
		}
	}
	return nil
}
