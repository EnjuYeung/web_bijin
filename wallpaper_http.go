package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
)

// wallID is a stable UUID-shaped id of one photo version (UUIDv8 layout).
func wallID(v wallpaper) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("bijin-wallpaper|%d|%s", v.PhotoID, v.SourceVersion)))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x80
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var (
	wallSHA     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	wallName    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	wallNumber  = regexp.MustCompile(`^[0-9]{1,6}$`)
	wallOrients = map[string]bool{"landscape": true, "portrait": true, "square": true}
)

// parseWallQuery reads the parameters nas-background accepted. Unknown ones
// are ignored, so a page may add one to tell two backgrounds apart.
func parseWallQuery(q url.Values) (f wallFilter, format string, err error) {
	one := func(name string, valid func(string) bool) (string, error) {
		values := q[name]
		if len(values) == 0 {
			return "", nil
		}
		if len(values) > 1 || !valid(values[0]) {
			return "", fmt.Errorf("invalid %s", name)
		}
		return values[0], nil
	}
	size := func(name string) (n int, err error) {
		_, err = one(name, func(v string) bool {
			n, _ = strconv.Atoi(v)
			return wallNumber.MatchString(v) && n >= 1 && n <= 100_000
		})
		if err != nil {
			return 0, err
		}
		return n, nil
	}
	if f.orientation, err = one("orientation", func(v string) bool { return wallOrients[v] }); err != nil {
		return
	}
	if f.profile, err = one("profile", wallName.MatchString); err != nil {
		return
	}
	if f.minW, err = size("minWidth"); err != nil {
		return
	}
	if f.minH, err = size("minHeight"); err != nil {
		return
	}
	if format, err = one("format", func(v string) bool { return v == "redirect" || v == "json" }); err != nil {
		return
	}
	if format == "" {
		format = "redirect"
	}
	return f, format, nil
}

// publicHeaders lets any website embed or fetch wallpapers: they carry no
// cookies and nothing private.
func publicHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Access-Control-Expose-Headers", "ETag, Content-Range, Accept-Ranges")
}

func handleWallpaperPreflight(w http.ResponseWriter, r *http.Request) {
	publicHeaders(w)
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, If-None-Match")
	w.Header().Set("Access-Control-Max-Age", "86400")
	w.WriteHeader(http.StatusNoContent)
}

// handleRandomWallpaper redirects to a random wallpaper by default, or
// describes it with format=json; 204 means nothing matches.
func handleRandomWallpaper(w http.ResponseWriter, r *http.Request, photos *photoProcessor) {
	publicHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
	f, format, err := parseWallQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	v, ok, err := photos.pickWallpaper(f)
	if err != nil {
		if errors.Is(err, errDerivativeUnavailable) {
			http.Error(w, "wallpaper unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list failed"})
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if format == "redirect" {
		http.Redirect(w, r, v.mediaPath(), http.StatusFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"background": map[string]any{"id": wallID(v), "width": v.PhotoW, "height": v.PhotoH,
			"orientation": v.Orientation, "dominantColor": v.Color},
		"variant": map[string]any{"profile": v.Profile, "width": v.Width, "height": v.Height,
			"mime": "image/webp", "bytes": v.Bytes, "sha256": v.SHA256, "path": v.mediaPath()},
		"url": v.mediaPath(),
	})
}
