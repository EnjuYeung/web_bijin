package main

import (
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed all:web
var webEmbed embed.FS

func newRouter(st *store, sc *scanner, thumbs *thumbCache, sources *sourceSet, tz string, gate *authGate) http.Handler {
	webFS, err := fs.Sub(webEmbed, "web")
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	newUploadAPI(st, sc, sources).routes(mux, gate)
	sharing := newShareAPI(st, sources)
	sharing.learnFormat = sc.photos.learnCheckedFormat
	sharing.resync = func(id int64) { sc.photos.repair(id) }
	sharing.routes(mux, gate)
	newBatchAPI(sharing).routes(mux, gate)
	(&organizeAPI{store: st}).routes(mux, gate)
	newRecognizerAPI(st).routes(mux, gate)
	// Public for Compose and the page's time zone only. Scan progress and its
	// errors name internal hosts and files, so they stay behind login.
	mux.Handle("GET /api/health", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tz": tz})
	}))
	mux.Handle("GET /api/login-bg", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleLoginBg(w, r, sc.photos)
	}))
	// Random wallpapers for other websites: public, and only screen-sized
	// copies, never originals.
	mux.Handle("GET /v1/backgrounds/random", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleRandomWallpaper(w, r, sc.photos)
	}))
	mux.Handle("GET /media/sha256/{prefix}/{name}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sc.photos.serveWallpaperHash(w, r)
	}))
	mux.Handle("OPTIONS /v1/backgrounds/random", http.HandlerFunc(handleWallpaperPreflight))
	mux.Handle("OPTIONS /media/sha256/{prefix}/{name}", http.HandlerFunc(handleWallpaperPreflight))
	mux.Handle("POST /api/login", http.HandlerFunc(gate.handleLogin))
	mux.Handle("GET /api/login-options", http.HandlerFunc(gate.handleLoginOptions))
	mux.Handle("POST /logout", sameOrigin("请在相册页面里退出登录", false, http.HandlerFunc(handleLogout)))
	mux.Handle("GET /login", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate.signedIn(r) {
			http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFileFS(w, r, webFS, "login.html")
	}))
	mux.Handle("GET /_next/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		info, err := fs.Stat(webFS, name)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			if compressed, err := fs.Stat(webFS, name+".gz"); err == nil && compressed.Mode().IsRegular() {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Type", mime.TypeByExtension(filepath.Ext(name)))
				name += ".gz"
			}
		}
		http.ServeFileFS(w, r, webFS, name)
	}))
	mux.Handle("GET /favicon.svg", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, webFS, "favicon.svg")
	}))
	mux.Handle("GET /api/photos", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleList(w, r, st, sc, tz)
	})))
	mux.Handle("GET /api/albums", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleAlbums(w, r, st, sc, tz)
	})))
	mux.Handle("GET /thumb/sha256/{prefix}/{name}", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sc.photos.serveThumbHash(w, r)
	})))
	mux.Handle("GET /thumb/{id}", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleThumb(w, r, sc.photos)
	})))
	mux.Handle("GET /original/{id}", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleOriginal(w, r, st, sources)
	})))
	settings := &settingsAPI{store: st, scanner: sc, sources: sources}
	mux.Handle("GET /api/settings", gate.protect(http.HandlerFunc(settings.get)))
	mux.Handle("POST /api/storages", gate.protectWrite(settingsOriginError, true, settings.create))
	mux.Handle("PUT /api/storages/{id}", gate.protectWrite(settingsOriginError, true, settings.update))
	mux.Handle("DELETE /api/storages/{id}", gate.protectWrite(settingsOriginError, false, settings.remove))
	mux.Handle("POST /api/storages/test", gate.protectWrite(settingsOriginError, true, settings.test))
	mux.Handle("GET /{$}", gate.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFileFS(w, r, webFS, "index.html")
	})))
	return withLog(withHSTS(mux))
}

// withHSTS tells a browser that reached the site over HTTPS to use only
// HTTPS from then on, so a typed http:// address never carries the cookie.
func withHSTS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secureRequest(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func acceptsGzip(header string) bool {
	for _, encoding := range strings.Split(header, ",") {
		parts := strings.Split(encoding, ";")
		if !strings.EqualFold(strings.TrimSpace(parts[0]), "gzip") {
			continue
		}
		for _, parameter := range parts[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(key, "q") {
				quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || quality <= 0 || quality > 1 {
					return false
				}
			}
		}
		return true
	}
	return false
}

func handleList(w http.ResponseWriter, r *http.Request, st *store, sc *scanner, tz string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	seed, _ := strconv.ParseInt(r.URL.Query().Get("seed"), 10, 64)
	if seed == 0 {
		seed = time.Now().UnixNano()
		if seed < 0 {
			seed = -seed
		}
		if seed == 0 {
			seed = 1
		}
	}
	afterRank, afterID := parseCursor(r.URL.Query().Get("after"))
	var selectedAlbum *albumRef
	album := ""
	if r.URL.Query().Has("album") {
		albumID, ok := validAlbumID(r.URL.Query().Get("album"))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid album"})
			return
		}
		album = albumID
		selectedAlbum = &albumRef{ID: albumID, Name: albumDisplayName(albumID)}
	}
	shared := r.URL.Query().Get("shared") == "1"
	photos, total, next, err := st.photoPage(seed, album, afterRank, afterID, limit, shared)
	if err == nil && afterID == 0 {
		// An opened 大图地址 leads its first page, so the photo shows at once.
		if first, _ := strconv.ParseInt(r.URL.Query().Get("first"), 10, 64); first > 0 {
			photos, err = st.leadWith(photos, first, album, shared)
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list failed"})
		return
	}
	out := make([]photoItem, 0, len(photos))
	for _, p := range photos {
		out = append(out, makePhotoItem(p, tz))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"photos": out,
		"total":  total,
		"next":   next,
		"seed":   strconv.FormatInt(seed, 10),
		"tz":     tz,
		"status": sc.snapshot(),
		"album":  selectedAlbum,
	})
}

type albumRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type photoItem struct {
	ID      int64  `json:"id"`
	W       int    `json:"w"`
	H       int    `json:"h"`
	Name    string `json:"name"`
	Title   string `json:"title"`
	Format  string `json:"format"`
	Size    int64  `json:"size"`
	Thumb   string `json:"thumb"`
	Src     string `json:"src"`
	Mtime   int64  `json:"mtime"`
	Date    string `json:"date"`
	Year    int    `json:"year"`
	Version string `json:"version"`
}

func makePhotoItem(p photo, tz string) photoItem {
	date, year := formatDateInTZ(p.MtimeUnix, tz)
	thumb := fmt.Sprintf("/thumb/%d?v=%s", p.ID, photoVersion(p))
	if p.ThumbSHA != "" {
		thumb = derivativeURL("/thumb", p.ThumbSHA)
	}
	return photoItem{
		ID:      p.ID,
		W:       p.Width,
		H:       p.Height,
		Name:    filepath.ToSlash(p.RelPath),
		Title:   photoTitle(p.RelPath),
		Format:  photoFormat(p.RelPath),
		Size:    p.Size,
		Thumb:   thumb,
		Src:     fmt.Sprintf("/original/%d?v=%s", p.ID, photoVersion(p)),
		Mtime:   p.MtimeUnix,
		Date:    date,
		Year:    year,
		Version: photoShareVersion(p),
	}
}

func handleAlbums(w http.ResponseWriter, r *http.Request, st *store, sc *scanner, tz string) {
	albums, err := st.albumSummaries()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list failed"})
		return
	}
	links, err := st.albumPeopleMap()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list failed"})
		return
	}
	counts, err := st.albumShareCounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed"})
		return
	}
	type item struct {
		Shared    int       `json:"shared"`
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Count     int       `json:"count"`
		Cover     photoItem `json:"cover"`
		Added     int64     `json:"added"`
		AddedDate string    `json:"addedDate"`
		albumPeople
	}
	out := make([]item, 0, len(albums))
	for _, a := range albums {
		added, _ := formatDateInTZ(a.Added, tz)
		out = append(out, item{
			Shared:      counts[a.ID],
			ID:          a.ID,
			Name:        a.Name,
			Count:       a.Count,
			Cover:       makePhotoItem(a.Cover, tz),
			Added:       a.Added,
			AddedDate:   added,
			albumPeople: withModels(links[a.ID]),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"albums": out,
		"total":  len(out),
		"tz":     tz,
		"status": sc.snapshot(),
	})
}

func pickLimit(limit int) int {
	if limit <= 0 || limit > 80 {
		return 40
	}
	return limit
}

// handleLoginBg sends the login page to a random wallpaper of the screen's
// shape, or of any shape when there is none; originals stay behind login.
func handleLoginBg(w http.ResponseWriter, r *http.Request, photos *photoProcessor) {
	profile := "desktop-3840"
	if r.URL.Query().Get("orient") == "port" {
		profile = "mobile-1440"
	}
	w.Header().Set("Cache-Control", "no-store")
	v, ok, err := photos.pickWallpaper(wallFilter{profile: profile})
	if (err == nil && !ok) || errors.Is(err, errDerivativeUnavailable) {
		v, ok, err = photos.pickWallpaper(wallFilter{})
	}
	if err != nil {
		http.Error(w, "wallpaper unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, v.mediaPath(), http.StatusFound)
}

func handleThumb(w http.ResponseWriter, r *http.Request, photos *photoProcessor) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	thumb, err := photos.Thumbnail(r.Context(), id, r.Header.Get("If-None-Match"))
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "thumbnail temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("ETag", thumbnailETag(thumb.Photo))
	if r.URL.Query().Get("v") == photoVersion(thumb.Photo) {
		w.Header().Set("Cache-Control", "private, "+derivativeCache)
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	if thumb.NotModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", thumb.MIME)
	w.Header().Set("Content-Length", strconv.Itoa(len(thumb.Bytes)))
	_, _ = w.Write(thumb.Bytes)
}

func handleOriginal(w http.ResponseWriter, r *http.Request, st *store, source imageOpener) {
	w.Header().Set("Cache-Control", "no-store")
	p, ok := photoFromReq(w, r, st)
	if !ok {
		return
	}
	if !photoVisible(p) {
		http.NotFound(w, r)
		return
	}
	sources, ok := source.(*sourceSet)
	if !ok {
		http.Error(w, "original temporarily unavailable", http.StatusBadGateway)
		return
	}
	src, rel, err := sources.originalSource(p.sourceKey())
	if errors.Is(err, errSourceNotConfigured) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "original temporarily unavailable", http.StatusBadGateway)
		return
	}
	if !src.matchesIndexedKey(p, rel) {
		http.NotFound(w, r)
		return
	}
	policy := privateOriginal
	if r.URL.Query().Get("retry") != "" {
		policy = freshPrivateOriginal
	}
	link, err := src.signOriginal(r.Context(), originalKey{rel: rel, version: photoVersion(p), versionID: p.VersionID, method: r.Method}, p.MIME, policy)
	if err != nil || !sources.stillSource(p.sourceKey(), src) {
		if err != nil && r.Context().Err() == nil {
			service.add(func(t *serviceTotals) { t.SignFailures++ })
			slog.Warn("sign private original", "photo", p.ID, "error_type", fmt.Sprintf("%T", err))
		}
		http.Error(w, "original temporarily unavailable", http.StatusBadGateway)
		return
	}
	if imageExtension(p.MIME) != "" {
		w.Header().Set("Cache-Control", "private, max-age=3600")
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", link)
	w.WriteHeader(http.StatusFound)
}

func photoFromReq(w http.ResponseWriter, r *http.Request, st *store) (photo, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return photo{}, false
	}
	p, ok, err := st.getByID(id)
	if err != nil {
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return photo{}, false
	}
	if !ok {
		http.NotFound(w, r)
		return photo{}, false
	}
	return p, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

const settingsOriginError = "只能从相册网站修改设置"

// sameOrigin guards every route that changes something: it refuses requests
// a browser sends from another website, where the session cookie alone is not
// enough. With jsonBody it also needs a JSON body, which a plain form cannot
// send. Routes are registered through it, so a handler cannot forget it.
func sameOrigin(message string, jsonBody bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fromThisSite(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": message})
			return
		}
		if jsonBody && strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]) != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "请使用 JSON 请求"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// protectWrite is a signed-in write from this site's own pages.
func (g *authGate) protectWrite(message string, jsonBody bool, h http.HandlerFunc) http.Handler {
	return g.protect(sameOrigin(message, jsonBody, h))
}

func fromThisSite(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	if raw := r.Header.Get("Origin"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
	}
	return true
}

func withLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(lw, r)
		service.responded(r.URL.Path, lw.code)
		if (strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/health") || strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/i/") || strings.HasPrefix(r.URL.Path, "/original/") || lw.code >= 400 {
			path := r.URL.Path
			if strings.HasPrefix(path, "/i/") {
				path = "/i/[share]"
			}
			slog.Info("http", "method", r.Method, "path", path, "code", lw.code, "ms", time.Since(start).Milliseconds())
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func photoVersion(p photo) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", p.SourceVersion, p.Size, p.MtimeUnix)))
	return fmt.Sprintf("%x", sum[:12])
}
