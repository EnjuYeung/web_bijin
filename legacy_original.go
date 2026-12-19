package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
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
	key, err := src.objectKey(rel)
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
	mime := http.DetectContentType(raw)
	if imageExtension(mime) == "" {
		return "", errOriginalFormatUnknown
	}
	if !p.sources.stillSource(current.sourceKey(), src) {
		return "", errSourceUnconfirmed
	}
	_, err = p.store.db.ExecContext(ctx, "UPDATE photos SET mime=? WHERE id=? AND rel_path=? AND source_version=? AND size=? AND mime='' AND broken=0",
		mime, current.ID, current.sourceKey(), current.SourceVersion, current.Size)
	return mime, err
}

const (
	formatReaders     = 4
	formatMaxFailures = 50
)

// learnMissingFormats works through all photos without a recorded format in
// the background, a few at a time and without taking work slots. It ends when
// none is left; after a storage fault it tries again later.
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

func (p *photoProcessor) learnFormats(ctx context.Context) (learned, failed int64, err error) {
	ids, err := p.store.photosWithoutFormat(ctx)
	if err != nil {
		return 0, 0, err
	}
	var ok, bad atomic.Int64
	var wg sync.WaitGroup
	next := make(chan int64)
	for range formatReaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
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
		}()
	}
feed:
	for _, id := range ids {
		if bad.Load() >= formatMaxFailures {
			break // the storage is down; do not ask it for every photo
		}
		select {
		case next <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return ok.Load(), bad.Load(), ctx.Err()
}

func (s *store) photosWithoutFormat(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM photos WHERE mime='' AND storage_id>0 AND "+visiblePhotos+" ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
