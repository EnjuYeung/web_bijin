package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"
)

// Wallpapers put off while other photos wait. Encoding them takes most of a
// photo's processing, so a pass that has just published its photo while
// others are being read or waiting keeps the spooled original on disk and
// leaves the wallpapers to a background job instead of holding its slots. The
// job runs once no photo pass needs the slots, decodes the kept original and
// saves the wallpapers if the photo still has that version. A restart drops
// the kept originals; the startup scan makes the missing wallpapers.

// laterBacklog bounds the originals kept on disk. Beyond it, a pass makes its
// wallpapers itself as before.
const laterBacklog = 2 << 30

var errLaterSkipped = errors.New("photo removed or replaced while its wallpapers waited")

// queuedPhoto is what a job checks before saving: a deleted photo's ID may
// come back for another file with the same content, hence the key.
type queuedPhoto struct {
	id           int64
	key, version string
}

func queuedOf(target photo) queuedPhoto {
	return queuedPhoto{id: target.ID, key: target.sourceKey(), version: target.SourceVersion}
}

type laterWallpapers struct {
	photo    photo
	original string // spooled original, removed when the job ends
	size     int64
	noticed  time.Time // the notification, or when the photo was put off
	source   string
}

// putOff hands the wallpapers of a just-published photo to a background job
// when other photos are busy. It refuses for a big image that needs every
// generation slot, when nothing else is waiting, or when the backlog is
// full: the caller then makes them itself. Caller holds the photo lock and a
// spool slot; on success the spooled file belongs to the job.
func (p *photoProcessor) putOff(ctx context.Context, target photo, f *os.File, slots int64) bool {
	if slots != 1 || !p.thumbs.spool.state.othersBusy() {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	p.mu.Lock()
	if p.laterBytes+info.Size() > p.laterLimit {
		p.mu.Unlock()
		return false
	}
	p.laterBytes += info.Size()
	p.queued[queuedOf(target)]++
	p.mu.Unlock()
	_ = f.Close()
	job := laterWallpapers{photo: target, original: f.Name(), size: info.Size(), noticed: time.Now()}
	if t := traceOf(ctx); t != nil {
		job.noticed, job.source = t.noticed, t.source
	}
	p.later.Add(1)
	go p.runLater(ctx, job)
	return true
}

// isQueued reports whether a job will make this photo version's wallpapers.
func (p *photoProcessor) isQueued(target photo) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queued[queuedOf(target)] > 0
}

// runLater makes the wallpapers and logs one "wallpapers later" line with the
// same timing fields as a storage event (sync_trace.go).
func (p *photoProcessor) runLater(ctx context.Context, job laterWallpapers) {
	defer p.later.Done()
	trace := &syncTrace{noticed: job.noticed, start: time.Now()}
	err := p.saveLater(withSyncTrace(ctx, trace), job)
	_ = os.Remove(job.original)
	p.mu.Lock()
	p.laterBytes -= job.size
	if q := queuedOf(job.photo); p.queued[q] > 1 {
		p.queued[q]--
	} else {
		delete(p.queued, q)
	}
	p.mu.Unlock()
	var line []any
	if job.source != "" {
		line = append(line, "source", job.source)
	}
	line = append(append(line, "path", job.photo.RelPath), trace.attrs()...)
	switch {
	case errors.Is(err, errLaterSkipped):
		slog.Info("wallpapers later", append(line, "skipped", err)...)
	case err != nil:
		// The next scan makes them.
		slog.Warn("wallpapers later", append(line, "err", err)...)
	default:
		slog.Info("wallpapers later", line...)
	}
}

func (p *photoProcessor) saveLater(ctx context.Context, job laterWallpapers) error {
	waiting := time.Now()
	if err := p.thumbs.generation.acquireLater(ctx); err != nil {
		return err
	}
	traceOf(ctx).waited(waiting)
	made, err := p.encodeLater(ctx, job)
	p.thumbs.generation.releaseLater()
	if err != nil {
		return err
	}
	waiting = time.Now()
	unlock, err := p.lock(ctx, job.photo.sourceKey())
	traceOf(ctx).waited(waiting)
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.stillPublished(job.photo); err != nil {
		return err
	}
	if err := p.commitWallpapers(ctx, job.photo, made); err != nil {
		return err
	}
	traceOf(ctx).wallpapersSaved()
	return nil
}

// encodeLater runs in the generation slot, without the photo lock.
func (p *photoProcessor) encodeLater(ctx context.Context, job laterWallpapers) ([]madeWallpaper, error) {
	// Checked again under the lock before saving; this only spares the work.
	if err := p.stillPublished(job.photo); err != nil {
		return nil, err
	}
	f, err := os.Open(job.original)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := p.thumbs.decodeImage(ctx, f)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	profiles, err := p.missingWallpapers(job.photo)
	if err != nil {
		return nil, err
	}
	return encodeWallpapers(ctx, img, profiles)
}

// stillPublished checks the index still has this version of the photo. A
// deleted photo's ID may already belong to another photo.
func (p *photoProcessor) stillPublished(want photo) error {
	current, ok, err := p.store.getByID(want.ID)
	if err != nil {
		return err
	}
	if !ok || current.Broken || current.sourceKey() != want.sourceKey() || current.SourceVersion != want.SourceVersion || current.Size != want.Size || current.VersionID != want.VersionID {
		return errLaterSkipped
	}
	return nil
}
