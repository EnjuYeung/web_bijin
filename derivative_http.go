package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

var errDerivativeUnavailable = errors.New("derivative file unavailable")

func derivativeURL(root, sha string) string {
	return root + "/sha256/" + sha[:2] + "/" + sha + ".webp"
}

func parseDerivativePath(prefix, name string) (string, bool) {
	sha, ok := strings.CutSuffix(name, ".webp")
	return sha, ok && wallSHA.MatchString(sha) && prefix == sha[:2]
}

func serveWebP(w http.ResponseWriter, r *http.Request, f *os.File, sha, visibility string) {
	defer f.Close()
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", visibility+", "+derivativeCache)
	w.Header().Set("ETag", "\""+sha+"\"")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (p *photoProcessor) serveThumbHash(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sha, ok := parseDerivativePath(r.PathValue("prefix"), r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		d, err := p.store.derivativeByHash(sha, true)
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			break
		}
		f, err := p.thumbs.files.open(d)
		if err == nil {
			serveWebP(w, r, f, sha, "private")
			return
		}
		if attempt == 0 {
			service.add(func(t *serviceTotals) { t.Missing++ })
		}
		if attempt != 0 {
			break
		}
		owners, err := p.store.derivativeOwners(sha, true)
		if err != nil || len(owners) == 0 {
			break
		}
		done := p.repair(owners[0].ID)
		wait := time.NewTimer(1200 * time.Millisecond)
		select {
		case <-r.Context().Done():
		case <-wait.C:
		case <-done:
		}
		wait.Stop()
	}
	http.Error(w, "thumbnail temporarily unavailable", http.StatusServiceUnavailable)
}

func (p *photoProcessor) serveWallpaperHash(w http.ResponseWriter, r *http.Request) {
	publicHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
	sha, ok := parseDerivativePath(r.PathValue("prefix"), r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	v, err := p.store.wallpaperByHash(sha)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "wallpaper temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	f, err := p.thumbs.openWallpaper(v)
	if err != nil {
		service.add(func(t *serviceTotals) { t.Missing++ })
		p.repair(v.PhotoID)
		http.Error(w, "wallpaper temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	serveWebP(w, r, f, sha, "public")
}

func (p *photoProcessor) pickWallpaper(filter wallFilter) (wallpaper, bool, error) {
	var excluded map[wallReference]bool
	for range 8 {
		v, ok, err := p.store.randomWallpaperExcept(filter, excluded)
		if err != nil {
			return wallpaper{}, false, err
		}
		if !ok {
			break
		}
		if p.thumbs.wallpaperReady(v) {
			return v, true, nil
		}
		if excluded == nil {
			excluded = make(map[wallReference]bool)
		}
		excluded[wallReference{v.PhotoID, v.Profile}] = true
		service.add(func(t *serviceTotals) { t.Missing++ })
		p.repair(v.PhotoID)
	}
	if len(excluded) != 0 {
		return wallpaper{}, false, errDerivativeUnavailable
	}
	return wallpaper{}, false, nil
}

// Repair shares the same keyed synchronization and work limits as ingestion.
// Keep this queue bounded since the wallpaper route is publicly accessible.
func (p *photoProcessor) repair(id int64) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if job := p.repairs[id]; job != nil {
		return job
	}
	if len(p.repairs) >= p.workers*8 || p.repairCtx.Err() != nil {
		return nil
	}
	done := make(chan struct{})
	p.repairs[id] = done
	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.repairs, id)
			p.mu.Unlock()
			close(done)
		}()
		ctx, cancel := context.WithTimeout(p.repairCtx, 2*time.Minute)
		defer cancel()
		for attempt := 0; attempt < 2; attempt++ {
			current, ok, err := p.store.getByID(id)
			if err != nil || !ok || !photoVisible(current) {
				return
			}
			if current.MIME == "" {
				if _, err := p.learnOriginalFormat(ctx, current); err != nil {
					slog.Warn("legacy original format", "photo", id, "error_type", fmt.Sprintf("%T", err))
				}
			}
			result := p.SyncKey(ctx, current.sourceKey())
			if result.Err == nil || !result.Retryable || ctx.Err() != nil {
				return
			}
			slog.Warn("derivative repair", "photo", id, "attempt", attempt+1)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
	}()
	return done
}
