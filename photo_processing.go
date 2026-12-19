package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"sync"
	"time"
)

// photoResult describes this attempt's version, never a previous usable photo.
// A known bad version has Invalid=true and Err=nil: scans don't count it again.
type photoResult struct {
	Version         string
	AlbumUsable     bool
	WallpapersReady bool
	// WallpapersQueued: the photo is in the album and a background job makes
	// its wallpapers from the original already read (wallpaper_later.go).
	WallpapersQueued bool
	Invalid          bool
	InvalidReason    string
	Missing          bool
	Retryable        bool
	Err              error
}

var errSourceChanged = errors.New("photo source changed during processing")

// wallpaperWork says what a pass does about the photo's wallpapers.
type wallpaperWork int

const (
	// noWallpapers: missing-thumbnail requests leave them to scans and events.
	noWallpapers wallpaperWork = iota
	// wallpapersNow: scans and recovery make them in the same pass.
	wallpapersNow
	// wallpapersSoon: notifications and uploads put them off while other
	// photos are busy, so new photos reach the album first.
	wallpapersSoon
)

// photoProcessor owns all per-photo sequencing. Callers schedule work, but
// never acquire its locks or inspect files to decide whether processing finished.
type photoProcessor struct {
	store     *store
	thumbs    *thumbCache
	sources   *sourceSet
	maxPixels int64
	workers   int
	mu        sync.Mutex
	keys      map[string]*photoLock
	// Wallpapers put off (wallpaper_later.go): jobs per photo version, and the
	// bytes of the originals kept for them.
	queued     map[queuedPhoto]int
	laterBytes int64
	laterLimit int64
	later      sync.WaitGroup
	repairCtx  context.Context
	repairs    map[int64]chan struct{}
	// formatResume is, by storage, the photo at which recording formats
	// stopped after too many failures (legacy_original.go).
	formatResume map[int64]int64
}

type photoLock struct {
	gate  chan struct{}
	users int
}

func newPhotoProcessor(st *store, thumbs *thumbCache, sources *sourceSet, maxPixels int64) *photoProcessor {
	thumbs.store = st
	return &photoProcessor{store: st, thumbs: thumbs, sources: sources, maxPixels: maxPixels,
		workers: thumbs.workers, keys: make(map[string]*photoLock), queued: make(map[queuedPhoto]int), laterLimit: laterBacklog,
		repairCtx: context.Background(), repairs: make(map[int64]chan struct{}), formatResume: make(map[int64]int64)}
}

func (p *photoProcessor) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	l := p.keys[key]
	if l == nil {
		l = &photoLock{gate: make(chan struct{}, 1)}
		p.keys[key] = l
	}
	l.users++
	p.mu.Unlock()
	releaseRef := func() {
		p.mu.Lock()
		l.users--
		if l.users == 0 {
			delete(p.keys, key)
		}
		p.mu.Unlock()
	}
	select {
	case l.gate <- struct{}{}:
		unlock := func() { <-l.gate; releaseRef() }
		if err := ctx.Err(); err != nil {
			unlock()
			return nil, err
		}
		return unlock, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func processingFailure(version string, err error) photoResult {
	return photoResult{Version: version, Retryable: true, Err: err}
}

// ApplyListed reuses scan metadata. Unchanged, complete versions need no Stat.
// Before reading, metadata is checked again after every resource wait.
func (p *photoProcessor) ApplyListed(ctx context.Context, object sourceObject) photoResult {
	unlock, err := p.lock(ctx, object.Key)
	if err != nil {
		return processingFailure(object.Version, err)
	}
	defer unlock()
	return p.process(ctx, object, wallpapersNow, false)
}

// SyncKey resolves the current source state inside the photo lock, including
// deletion. It never trusts the version or operation in a notification.
func (p *photoProcessor) SyncKey(ctx context.Context, key string) photoResult {
	waiting := time.Now()
	unlock, err := p.lock(ctx, key)
	traceOf(ctx).waited(waiting)
	if err != nil {
		return processingFailure("", err)
	}
	defer unlock()
	return p.sync(ctx, key, wallpapersSoon)
}

func (p *photoProcessor) sync(ctx context.Context, key string, work wallpaperWork) photoResult {
	object, err := p.stat(ctx, key)
	if isNotFound(err) {
		existing, ok, lookupErr := p.store.getBySourceKey(key)
		if lookupErr != nil {
			return processingFailure("", lookupErr)
		}
		if ok {
			if err := p.remove(existing); err != nil {
				return processingFailure("", err)
			}
			traceOf(ctx).inAlbum()
		}
		return photoResult{Missing: true}
	}
	if err != nil {
		return processingFailure("", err)
	}
	return p.process(ctx, object, work, false)
}

// stat reads a source's current version; a traced event counts the time.
func (p *photoProcessor) stat(ctx context.Context, key string) (sourceObject, error) {
	defer traceOf(ctx).fetched(time.Now())
	return p.sources.Stat(ctx, key)
}

func (p *photoProcessor) validate(ctx context.Context, object sourceObject) error {
	current, err := p.stat(ctx, object.Key)
	if err != nil {
		return err
	}
	if !sameSourceVersion(object, current) {
		return errSourceChanged
	}
	return ctx.Err()
}

// modifiedElsewhen compares a listed time with the indexed one. Listings and
// HEAD round the same time differently, hence the second of tolerance.
func modifiedElsewhen(object sourceObject, indexed photo) bool {
	apart := object.Mtime.Unix() - indexed.MtimeUnix
	return apart < -1 || apart > 1
}

func sameSourceVersion(want, current sourceObject) bool {
	return want.Version == current.Version && (want.Size == 0 || current.Size == want.Size) &&
		(want.VersionID == "" || current.VersionID == want.VersionID)
}

// process holds the photo lock. Thumbnail-only requests follow the same
// validation and publication rules but leave wallpaper work to scans/events.
func (p *photoProcessor) process(ctx context.Context, object sourceObject, work wallpaperWork, retryInvalid bool) photoResult {
	result := photoResult{Version: object.Version}
	fail := func(err error) photoResult {
		result.Err, result.Retryable = err, true
		return result
	}
	scope, err := p.sources.scope(object.Key)
	if err != nil {
		return fail(err)
	}
	existing, ok, err := p.store.getBySourceKey(object.Key)
	if err != nil {
		return fail(err)
	}
	same := ok && existing.SourceVersion == object.Version && existing.Size == object.Size
	if same && existing.VersionID != "" {
		if !object.Checked && modifiedElsewhen(object, existing) {
			// The same bytes uploaded again keep their ETag but are a new version
			// in a versioned bucket. Only this photo is asked about.
			observed, err := p.stat(ctx, object.Key)
			if err != nil {
				return fail(err)
			}
			if !sameSourceVersion(object, observed) {
				return fail(errSourceChanged)
			}
			object = observed
		}
		same = !object.Checked || object.VersionID == existing.VersionID
	}
	if same && existing.Broken && !retryInvalid {
		result.Invalid = true
		result.InvalidReason = existing.InvalidReason
		return result
	}
	cached := false
	if same && photoVisible(existing) {
		cached, err = p.thumbs.thumbReady(existing)
		if err != nil {
			return fail(err)
		}
	}
	if ok && !same && photoVisible(existing) {
		// Confirm the change before hiding the old version; a stale listing is
		// not enough. Keep the photo ID and permit generation while it updates.
		if err := p.validate(ctx, object); err != nil {
			return fail(err)
		}
		pending := existing
		pending.Broken, pending.SourceVersion = true, ""
		if _, err := p.store.savePhoto(pending, scope, nil); err != nil {
			return fail(err)
		}
	}
	if cached {
		result.AlbumUsable = true
		result.WallpapersReady, err = p.wallpapersReady(existing)
		if err != nil {
			return fail(err)
		}
		result.WallpapersQueued = !result.WallpapersReady && p.isQueued(existing)
		if work == noWallpapers || result.WallpapersReady || result.WallpapersQueued {
			return result
		}
	}
	waiting := time.Now()
	if err := p.thumbs.spool.Acquire(ctx, 1); err != nil {
		return fail(err)
	}
	traceOf(ctx).waited(waiting)
	defer p.thumbs.spool.Release(1)
	observed, err := p.stat(ctx, object.Key)
	if err != nil {
		return fail(err)
	}
	if !sameSourceVersion(object, observed) {
		return fail(errSourceChanged)
	}
	object.VersionID = observed.VersionID
	f, err := p.thumbs.readVersion(ctx, object)
	if err != nil {
		return fail(err)
	}
	kept := false // the original went to a job making the wallpapers later
	defer func() {
		if !kept {
			f.Close()
			os.Remove(f.Name())
		}
	}()

	var d decoded
	slots := int64(1)
	info, format, headerErr := image.DecodeConfig(f)
	processErr := headerErr
	if headerErr != nil {
		processErr = classifyDecodeError(headerErr)
	} else {
		exclusive, budgetErr := imageBudget(info, format, p.maxPixels)
		if budgetErr != nil {
			processErr = &invalidImageError{budgetErr}
		} else {
			if exclusive {
				slots = int64(p.workers)
			}
			waiting := time.Now()
			if err := p.thumbs.generation.Acquire(ctx, slots); err != nil {
				return fail(err)
			}
			traceOf(ctx).waited(waiting)
			defer p.thumbs.generation.Release(slots)
			if err := p.validate(ctx, object); err != nil {
				return fail(err)
			}
			d, processErr = p.thumbs.decodeVersion(ctx, f)
		}
	}
	// Check successful reads and confirmed decode failures alike: obsolete
	// bytes must not replace a usable photo or mark the new version as broken.
	if err := p.validate(ctx, object); err != nil {
		return fail(err)
	}
	target := photo{ID: existing.ID, SourceKey: object.Key, RelPath: object.RelPath,
		Size: object.Size, MtimeUnix: object.Mtime.Unix(), SourceVersion: object.Version,
		MIME: imageMIME(format), VersionID: object.VersionID}
	if processErr != nil {
		var invalid *invalidImageError
		if !errors.As(processErr, &invalid) {
			return fail(processErr)
		}
		target.Broken = true
		target.InvalidReason = "无法解码图片"
		result.InvalidReason = target.InvalidReason
		var pixelErr *imagePixelLimitError
		if errors.As(processErr, &pixelErr) {
			target.InvalidReason = pixelErr.message()
			result.InvalidReason = target.InvalidReason
		}
		id, err := p.store.savePhoto(target, scope, nil)
		if err != nil {
			return fail(err)
		}
		target.ID = id
		if err := p.store.deleteWallpapers(id); err != nil {
			return fail(err)
		}
		result.AlbumUsable, result.WallpapersReady = false, false
		result.Invalid, result.Err = true, processErr
		return result
	}
	target.Width, target.Height = d.w, d.h
	if !cached {
		if err := p.validate(ctx, object); err != nil {
			return fail(err)
		}
		err := p.thumbs.files.publish(d.thumb, d.tw, d.th, func(thumb derivative) error {
			id, err := p.store.savePhoto(target, scope, &thumb)
			target.ID = id
			return err
		})
		if err != nil {
			return fail(err)
		}
		traceOf(ctx).inAlbum()
	} else {
		target = existing
		if mime := imageMIME(format); target.MIME == "" && mime != "" {
			// The whole original was just read; a GIF gets no wallpapers.
			if err := p.store.recordFormat(ctx, target, mime); err != nil {
				return fail(err)
			}
			target.MIME = mime
		}
	}
	// This publication precedes wallpaper encoding; cached reads need no lock.
	result.AlbumUsable = true
	result.WallpapersReady, err = p.wallpapersReady(target)
	if err != nil {
		return fail(err)
	}
	if work == noWallpapers || result.WallpapersReady {
		return result
	}
	if work == wallpapersSoon && !cached && p.putOff(ctx, target, f, slots) {
		kept = true
		result.WallpapersQueued = true
		return result
	}
	if err := p.saveWallpapers(ctx, target, d.img); err != nil {
		return fail(err)
	}
	traceOf(ctx).wallpapersSaved()
	result.WallpapersReady = true
	return result
}

type photoThumbnail struct {
	Photo       photo
	Bytes       []byte
	MIME        string
	NotModified bool
}

func thumbnailETag(p photo) string { return fmt.Sprintf(`"%d-%s"`, p.ID, photoVersion(p)) }

// Thumbnail returns metadata and bytes of the same indexed version. Its fast
// path also works while that version's wallpapers are still being encoded.
func (p *photoProcessor) Thumbnail(ctx context.Context, id int64, ifNoneMatch string) (photoThumbnail, error) {
	current, ok, err := p.store.getByID(id)
	if err != nil {
		return photoThumbnail{}, err
	}
	if !ok || current.Broken {
		return photoThumbnail{}, os.ErrNotExist
	}
	if ifNoneMatch == thumbnailETag(current) {
		ready, err := p.thumbs.thumbReady(current)
		if err != nil {
			return photoThumbnail{}, err
		}
		if ready {
			return photoThumbnail{Photo: current, NotModified: true}, nil
		}
	}
	if thumb, err := p.readThumbnail(current); err == nil {
		return thumb, nil
	}
	unlock, err := p.lock(ctx, current.sourceKey())
	if err != nil {
		return photoThumbnail{}, err
	}
	defer unlock()
	// Another request may have repaired or replaced the photo while we waited.
	current, ok, err = p.store.getByID(id)
	if err != nil {
		return photoThumbnail{}, err
	}
	if !ok || current.Broken {
		return photoThumbnail{}, os.ErrNotExist
	}
	if thumb, err := p.readThumbnail(current); err == nil {
		return thumb, nil
	}
	result := p.sync(ctx, current.sourceKey(), noWallpapers)
	if result.Err != nil {
		return photoThumbnail{}, result.Err
	}
	if !result.AlbumUsable {
		return photoThumbnail{}, os.ErrNotExist
	}
	current, ok, err = p.store.getByID(id)
	if err != nil {
		return photoThumbnail{}, err
	}
	if !ok || current.Broken {
		return photoThumbnail{}, os.ErrNotExist
	}
	return p.readThumbnail(current)
}

func (p *photoProcessor) readThumbnail(current photo) (photoThumbnail, error) {
	f, mime, err := p.thumbs.open(current)
	if err != nil {
		return photoThumbnail{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return photoThumbnail{Photo: current, Bytes: data, MIME: mime}, err
}

// RemoveIfUnchanged only removes the candidate's exact indexed version and
// only when its source is still absent. Replaced sources and failed reads stay.
func (p *photoProcessor) RemoveIfUnchanged(ctx context.Context, expected photo) (bool, error) {
	unlock, err := p.lock(ctx, expected.sourceKey())
	if err != nil {
		return false, err
	}
	defer unlock()
	current, ok, err := p.store.getBySourceKey(expected.sourceKey())
	if err != nil || !ok {
		return false, err
	}
	if current.ID != expected.ID || current.SourceVersion != expected.SourceVersion {
		return false, nil
	}
	_, err = p.stat(ctx, current.sourceKey())
	if err == nil {
		return false, nil
	}
	if !isNotFound(err) && !errors.Is(err, errSourceNotConfigured) {
		return false, err
	}
	if err := p.remove(current); err != nil {
		return false, err
	}
	return true, nil
}

func (p *photoProcessor) remove(current photo) error {
	return p.store.deleteByID(current.ID)
}
