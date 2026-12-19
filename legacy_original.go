package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
)

// learnOriginalFormat records the real format of a photo indexed before
// formats were kept, from the first bytes of its original. The storage's own
// Content-Type only follows the file name: some .jpg originals are PNG or WebP.
// Once recorded, neither viewing nor sharing reads the original again.
func (p *photoProcessor) learnOriginalFormat(ctx context.Context, current photo) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	unlock, err := p.lock(ctx, current.sourceKey())
	if err != nil {
		return "", err
	}
	defer unlock()
	src, rel, err := p.sources.originalSource(current.sourceKey())
	if err != nil {
		return "", err
	}
	object, err := src.Stat(ctx, rel)
	if err != nil {
		return "", err
	}
	if object.Version != current.SourceVersion || object.Size != current.Size {
		return "", errSourceChanged
	}
	return p.readFormat(ctx, current, src, object)
}

// learnCheckedFormat does the same for a caller that has just read the
// original's metadata, which is not asked for twice.
func (p *photoProcessor) learnCheckedFormat(ctx context.Context, current photo, src *s3PhotoSource, object sourceObject) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	unlock, err := p.lock(ctx, current.sourceKey())
	if err != nil {
		return "", err
	}
	defer unlock()
	return p.readFormat(ctx, current, src, object)
}

// readFormat reads the first bytes of exactly this object version. Caller
// holds the photo lock.
func (p *photoProcessor) readFormat(ctx context.Context, current photo, src *s3PhotoSource, object sourceObject) (string, error) {
	key, err := src.objectKey(object.RelPath)
	if err != nil {
		return "", err
	}
	client, err := src.conn(ctx)
	if err != nil {
		return "", err
	}
	options := minio.GetObjectOptions{VersionID: object.VersionID}
	if object.ETag != "" {
		if err := options.SetMatchETag(object.ETag); err != nil {
			return "", err
		}
	}
	if err := options.SetRange(0, min(object.Size-1, 511)); err != nil {
		return "", err
	}
	f, err := client.GetObject(ctx, src.cfg.Bucket, key, options)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 512))
	if err != nil {
		return "", err
	}
	// Without an ETag the request had no condition; the answer to it names the
	// time of what was read.
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if object.ETag == "" && !info.LastModified.Equal(object.Mtime) {
		return "", errSourceChanged
	}
	mime := http.DetectContentType(raw)
	if imageExtension(mime) == "" {
		return "", errOriginalFormatUnknown
	}
	if !p.sources.stillSource(current.sourceKey(), src) {
		return "", errSourceUnconfirmed
	}
	return mime, p.store.recordFormat(ctx, current, mime)
}

const (
	formatReaders     = 4
	formatMaxFailures = 50
)

// learnMissingFormats works through all photos without a recorded format in
// the background, a few at a time and without taking work slots. It ends when
// none is left; after failures it tries again later.
func (p *photoProcessor) learnMissingFormats(ctx context.Context) {
	for {
		learned, failed, err := p.learnFormats(ctx)
		if ctx.Err() != nil {
			return
		}
		if learned > 0 || failed > 0 || err != nil {
			slog.Info("original formats recorded", "learned", learned, "failed", failed, "err", err)
		}
		if failed == 0 && err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Minute):
		}
	}
}

// learnFormats makes one pass over every storage at once, so one that is down
// or holds many unreadable originals does not hold up the others. A storage
// with too many failures is left until the next pass, which goes on after the
// last photo tried.
func (p *photoProcessor) learnFormats(ctx context.Context) (learned, failed int64, err error) {
	missing, err := p.store.photosWithoutFormat(ctx)
	if err != nil {
		return 0, 0, err
	}
	var ok, bad atomic.Int64
	var wg sync.WaitGroup
	for storage, ids := range missing {
		wg.Go(func() {
			p.mu.Lock()
			from := p.formatResume[storage]
			p.mu.Unlock()
			stopped, l, f := p.learnStorageFormats(ctx, startAfter(ids, from))
			ok.Add(l)
			bad.Add(f)
			p.mu.Lock()
			p.formatResume[storage] = stopped
			p.mu.Unlock()
		})
	}
	wg.Wait()
	return ok.Load(), bad.Load(), ctx.Err()
}

// startAfter turns descending ids so that those below from come first.
func startAfter(ids []int64, from int64) []int64 {
	i := slices.IndexFunc(ids, func(id int64) bool { return id < from })
	if i <= 0 {
		return ids
	}
	return append(slices.Clone(ids[i:]), ids[:i]...)
}

// learnStorageFormats returns the last photo tried when it stopped early.
func (p *photoProcessor) learnStorageFormats(ctx context.Context, ids []int64) (stopped, learned, failed int64) {
	var ok, bad atomic.Int64
	var wg sync.WaitGroup
	next := make(chan int64)
	for range formatReaders {
		wg.Go(func() {
			for id := range next {
				current, found, err := p.store.getByID(id)
				if err == nil && (!found || !photoVisible(current) || current.MIME != "") {
					continue // removed, replaced or already recorded meanwhile
				}
				if err == nil {
					_, err = p.learnOriginalFormat(ctx, current)
				}
				if err != nil {
					bad.Add(1)
				} else {
					ok.Add(1)
				}
			}
		})
	}
feed:
	for i, id := range ids {
		if bad.Load() >= formatMaxFailures {
			stopped = ids[i-1]
			break
		}
		select {
		case next <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return stopped, ok.Load(), bad.Load()
}

// photosWithoutFormat lists photo ids by storage, newest first.
func (s *store) photosWithoutFormat(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT storage_id, id FROM photos WHERE mime='' AND storage_id>0 AND "+visiblePhotos+" ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[int64][]int64)
	for rows.Next() {
		var storage, id int64
		if err := rows.Scan(&storage, &id); err != nil {
			return nil, err
		}
		ids[storage] = append(ids[storage], id)
	}
	return ids, rows.Err()
}
