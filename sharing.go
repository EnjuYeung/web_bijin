package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// Separate source-check limits let the owner manage a permit while visitors
// are waiting on the object store.
type shareAPI struct {
	store   *store
	sources *sourceSet
	public  slots
	owner   slots
	// learnFormat reads the first bytes of an original indexed before formats
	// were recorded; every other share only needs its metadata.
	learnFormat func(context.Context, photo, *s3PhotoSource, sourceObject) (string, error)
	// resync indexes one photo again in the background.
	resync func(id int64)
}

func newShareAPI(st *store, sources *sourceSet) *shareAPI {
	return &shareAPI{store: st, sources: sources, public: make(slots, 8), owner: make(slots, 2), resync: func(int64) {}}
}

type slots chan struct{}

func (s slots) acquire(ctx context.Context) (release func(), err error) {
	select {
	case s <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s
			return nil, err
		}
		return func() { <-s }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *shareAPI) routes(mux *http.ServeMux, gate *authGate) {
	mux.Handle("GET /api/photos/{id}/share", gate.protect(http.HandlerFunc(a.get)))
	mux.Handle("POST /api/photos/{id}/share", gate.protectWrite("请在相册页面里分享图片", true, a.create))
	mux.Handle("DELETE /api/photos/{id}/share", gate.protectWrite("请在相册页面里停止分享", true, a.stop))
	mux.HandleFunc("GET /i/{name}", a.media)
	mux.HandleFunc("OPTIONS /i/{name}", handleWallpaperPreflight)
}

func photoShareVersion(p photo) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", p.ID, p.sourceKey(), photoVersion(p))))
	return hex.EncodeToString(digest[:])
}

func (a *shareAPI) state(w http.ResponseWriter, p photo, sh photoShare) {
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, map[string]any{"active": sh.Token != "", "generation": sh.Generation,
		"version": photoShareVersion(p), "path": sh.path()})
}

func (a *shareAPI) get(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	p, ok := photoFromReq(w, r, a.store)
	if !ok {
		return
	}
	sh, err := a.store.shareForPhoto(p.ID)
	if err != nil {
		a.failure(w, r, p.ID, err)
		return
	}

	a.state(w, p, sh)
}

type shareWrite struct {
	Version    string `json:"version"`
	Generation *int64 `json:"generation"`
}

func readShareWrite(w http.ResponseWriter, r *http.Request) (shareWrite, bool) {
	var body shareWrite
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&body)
	if err == nil {
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			err = errors.New("extra body")
		}
	}
	if err != nil || body.Generation == nil || *body.Generation < 0 || len(body.Version) != 64 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "分享请求不完整，请重新打开图片"})
		return body, false
	}
	return body, true
}

func (a *shareAPI) selected(w http.ResponseWriter, r *http.Request, body shareWrite) (photo, bool) {
	p, ok := photoFromReq(w, r, a.store)
	if !ok {
		return p, false
	}
	if !photoVisible(p) || photoShareVersion(p) != body.Version {
		a.failure(w, r, p.ID, errSourceChanged)
		return p, false
	}
	return p, true
}

type sourceCheck int

const (
	sourceUnknown sourceCheck = iota // the source could not be asked just now
	sourceCurrent
	sourceChanged // gone, moved or holding another version than the permit
)

// checkOriginal uses the source resolved for this request, so changing a
// storage's address during HEAD cannot transfer a permit to the new source.
func (a *shareAPI) checkOriginal(ctx context.Context, p photo, permit photoShare) (*s3PhotoSource, sourceObject, string, error) {
	src, rel, err := a.sources.originalSource(p.sourceKey())
	if err != nil {
		return nil, sourceObject{}, "", err
	}
	if !src.matchesIndexedKey(p, rel) {
		return nil, sourceObject{}, "", errSourceChanged
	}
	scope := storageScope(src.cfg)
	if permit.Token != "" && (permit.Scope != scope || permit.SourceKey != p.sourceKey()) {
		return nil, sourceObject{}, "", errSourceChanged
	}
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	start := time.Now()
	object, err := src.Stat(ctx, rel)
	slog.Info("share source check", "photo", p.ID, "ms", time.Since(start).Milliseconds(), "ok", err == nil)
	if err != nil {
		return nil, sourceObject{}, "", err
	}
	if !a.sources.stillSource(p.sourceKey(), src) {
		return nil, sourceObject{}, "", errSourceUnconfirmed
	}
	if object.Version != p.SourceVersion || object.Size != p.Size || (p.VersionID != "" && p.VersionID != object.VersionID) {
		// The index is behind the storage. Without this, sharing would be
		// refused until a notification or a scan notices.
		a.resync(p.ID)
		return nil, sourceObject{}, "", errSourceChanged
	}
	if object.Size <= 0 || (permit.Token != "" && (permit.SourceVersion != object.Version || permit.Size != object.Size ||
		(permit.VersionID != "" && permit.VersionID != object.VersionID))) {
		return nil, sourceObject{}, "", errSourceChanged
	}
	return src, object, scope, nil
}

func (a *shareAPI) checkSource(ctx context.Context, p photo, sh photoShare) sourceCheck {
	_, _, _, err := a.checkOriginal(ctx, p, sh)
	switch {
	case err == nil:
		return sourceCurrent
	case shareSourceChanged(err):
		return sourceChanged
	default:
		return sourceUnknown
	}
}

func (a *shareAPI) prepare(ctx context.Context, p photo, current photoShare) (photoShare, error) {
	release, err := a.owner.acquire(ctx)
	if err != nil {
		return photoShare{}, err
	}
	defer release()
	src, object, scope, err := a.checkOriginal(ctx, p, current)
	if err != nil {
		return photoShare{}, err
	}
	mime := p.MIME
	if mime == "" && current.Token != "" {
		mime = current.MIME
	}
	if mime == "" && a.learnFormat != nil {
		if mime, err = a.learnFormat(ctx, p, src, object); err != nil {
			return photoShare{}, err
		}
	}
	extension := imageExtension(mime)
	if extension == "" {
		return photoShare{}, errOriginalFormatUnknown
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return photoShare{}, err
	}
	return photoShare{Token: base64.RawURLEncoding.EncodeToString(token[:]), SourceKey: p.sourceKey(),
		SourceVersion: p.SourceVersion, VersionID: object.VersionID,
		Scope: scope, MIME: mime, Extension: extension, Size: object.Size}, nil
}

var errOriginalFormatUnknown = errors.New("indexed original MIME is unavailable")

func (a *shareAPI) create(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	body, ok := readShareWrite(w, r)
	if !ok {
		return
	}
	p, ok := a.selected(w, r, body)
	if !ok {
		return
	}
	current, err := a.store.shareForPhoto(p.ID)
	if err != nil {
		a.failure(w, r, p.ID, err)
		return
	}
	if current.Generation != *body.Generation && !(current.Token != "" && current.Generation == *body.Generation+1) {
		a.failure(w, r, p.ID, errShareStateChanged)
		return
	}
	fresh, err := a.prepare(r.Context(), p, current)
	if err != nil {
		if shareSourceChanged(err) {
			if retireErr := a.store.retireStaleShare(p, *body.Generation); retireErr != nil {
				err = retireErr
			}
		}
		a.failure(w, r, p.ID, err)
		return
	}
	sh, err := a.store.saveShare(p, *body.Generation, fresh)
	if err != nil {
		a.failure(w, r, p.ID, err)
		return
	}
	a.state(w, p, sh)
}

func (a *shareAPI) stop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	body, ok := readShareWrite(w, r)
	if !ok {
		return
	}
	p, ok := a.selected(w, r, body)
	if !ok {
		return
	}
	sh, err := a.store.stopShare(p.ID, *body.Generation)
	if err != nil {
		a.failure(w, r, p.ID, err)
		return
	}
	a.state(w, p, sh)
}

func shareSourceChanged(err error) bool {
	return errors.Is(err, errSourceChanged) || errors.Is(err, errSourceNotConfigured) || isNotFound(err) || minio.ToErrorResponse(err).StatusCode == http.StatusPreconditionFailed
}

func (a *shareAPI) failure(w http.ResponseWriter, r *http.Request, id int64, err error) {
	w.Header().Set("Cache-Control", "no-store")
	code, message := http.StatusServiceUnavailable, "暂时无法读取原图，请稍后重试"
	if errors.Is(err, errShareStateChanged) {
		code, message = http.StatusConflict, "分享状态已改变，请重新核对后操作"
	} else if shareSourceChanged(err) {
		code, message = http.StatusConflict, "原图已改变或移走，请刷新图片后重新分享"
	} else if errors.Is(err, errOriginalFormatUnknown) {
		message = "原图格式待核对，请稍后重试"
	} else if r.Context().Err() == nil {
		slog.Warn("share original", "photo", id, "error_type", fmt.Sprintf("%T", err))
	}
	writeJSON(w, code, map[string]string{"error": message})
}

func (a *shareAPI) media(w http.ResponseWriter, r *http.Request) {
	publicHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	name := r.PathValue("name")
	token, extension, found := strings.Cut(name, ".")
	if !found || len(token) != base64.RawURLEncoding.EncodedLen(32) {
		http.NotFound(w, r)
		return
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		http.NotFound(w, r)
		return
	}
	sh, err := a.store.shareForToken(token)
	if err != nil {
		http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		return
	}
	if sh.Token == "" || sh.Extension != extension {
		http.NotFound(w, r)
		return
	}
	p, ok, err := a.store.getByID(sh.PhotoID)
	if err != nil {
		http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok || !photoVisible(p) || p.sourceKey() != sh.SourceKey || p.SourceVersion != sh.SourceVersion {
		a.retireMedia(w, r, sh)
		return
	}
	release, err := a.public.acquire(r.Context())
	if err != nil {
		return
	}
	defer release()
	src, object, _, err := a.checkOriginal(forVisitor(r.Context()), p, sh)
	if err != nil {
		if shareSourceChanged(err) {
			a.retireMedia(w, r, sh)
		} else {
			http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	dest, err := src.signOriginal(r.Context(), originalKey{rel: object.RelPath, version: object.Version,
		versionID: object.VersionID, method: r.Method}, sh.MIME, sharedOriginal)
	if err != nil {
		service.add(func(t *serviceTotals) { t.SignFailures++ })
		slog.Warn("sign shared original", "photo", p.ID, "error_type", fmt.Sprintf("%T", err))
		http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		return
	}
	current, err := a.store.shareForToken(token)
	if err != nil {
		http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		return
	}
	if current != sh || !a.sources.stillSource(p.sourceKey(), src) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Location", dest)
	w.WriteHeader(http.StatusFound)
}

func (a *shareAPI) retireMedia(w http.ResponseWriter, r *http.Request, sh photoShare) {
	if err := a.store.retireShare(sh.Token); err != nil {
		http.Error(w, "image unavailable", http.StatusServiceUnavailable)
		return
	}
	http.NotFound(w, r)
}
