package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"

	"github.com/gen2brain/webp"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/disintegration/imaging"
)

type thumbCache struct {
	dir string
	// wallDir holds the wallpapers, made from the same read as the thumbnail.
	wallDir string
	files   *derivativeFiles
	store   *store
	source  imageOpener
	edge    int
	// Separate limits bound spooled files and in-memory generation. Scanning,
	// storage events and missing-thumbnail requests share both limits;
	// wallpapers put off take a generation slot only when they are idle.
	spool      *slotLimit
	generation *slotLimit
	workers    int
}

func newThumbCache(dir, wallDir string, source imageOpener, workers int) *thumbCache {
	workers = max(1, workers)
	spool, generation := newSlotLimits(workers)
	return &thumbCache{dir: dir, wallDir: wallDir, source: source, edge: 720, files: newDerivativeFiles(filepath.Dir(dir)),
		spool: spool, generation: generation, workers: workers}
}

// clearSpool removes originals an earlier run left behind: interrupted reads
// and those kept for wallpapers put off. Call it before any processing; the
// startup scan makes the wallpapers still missing.
func (t *thumbCache) clearSpool() {
	for _, dir := range []string{t.dir, t.files.temporary} {
		for _, pattern := range []string{".source-*", "derivative-*"} {
			files, _ := filepath.Glob(filepath.Join(dir, pattern))
			for _, f := range files {
				_ = os.Remove(f)
			}
		}
	}
}

const imageReadTimeout = 45 * time.Second

// A bad image is only confirmed after its entire source was read successfully.
type invalidImageError struct{ err error }

func (e *invalidImageError) Error() string { return e.err.Error() }
func (e *invalidImageError) Unwrap() error { return e.err }

func (t *thumbCache) path(p photo) string {
	return filepath.Join(t.dir, fmt.Sprintf("%d-%s.jpg", p.ID, photoVersion(p)))
}
func (t *thumbCache) exists(p photo) bool {
	ready, _ := t.thumbReady(p)
	return ready
}

// thumbReady is whether open would succeed; an error means the index could
// not be asked.
func (t *thumbCache) thumbReady(p photo) (bool, error) {
	f, _, err := t.open(p)
	if errors.Is(err, errDerivativeUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	f.Close()
	return true, nil
}

// open returns errDerivativeUnavailable when the file is missing or unusable.
func (t *thumbCache) open(p photo) (*os.File, string, error) {
	mime := "image/webp"
	var f *os.File
	d, err := t.store.currentThumb(p.ID, p.SourceVersion)
	switch {
	case err == nil:
		f, err = t.files.open(d)
	case errors.Is(err, sql.ErrNoRows):
		mime = "image/jpeg"
		f, err = openOldThumb(t.path(p))
	default:
		return nil, "", err
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", errDerivativeUnavailable, err)
	}
	return f, mime, nil
}

// openOldThumb opens a JPEG made before 2026-12-19. Its length is not
// recorded, so only an empty file is known to be damaged.
func openOldThumb(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() == 0) {
		err = errors.New("empty or irregular thumbnail file")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// decoded is one fully read, valid and upright source image with its
// thumbnail. The image stays available for the wallpapers.
type decoded struct {
	img    image.Image
	thumb  []byte
	w, h   int
	tw, th int
}

// Caller holds a spool slot. Spooling to disk keeps remote I/O errors
// separate from invalid image bytes without retaining whole originals.
func (t *thumbCache) readVersion(ctx context.Context, object sourceObject) (file *os.File, resultErr error) {
	defer traceOf(ctx).fetched(time.Now())
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	if err := os.MkdirAll(t.files.temporary, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(t.files.temporary, ".source-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	var src readSeekCloser
	var errOpen error
	if source, ok := t.source.(interface {
		OpenVersion(context.Context, sourceObject) (readSeekCloser, error)
	}); ok && object.Version != "" {
		src, errOpen = source.OpenVersion(ctx, object)
	} else {
		src, errOpen = t.source.Open(ctx, object.Key)
	}
	err = errOpen
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(f, src)
	closeErr := src.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return f, nil
}

func (t *thumbCache) decodeVersion(ctx context.Context, f *os.File) (decoded, error) {
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	img, err := t.decodeImage(ctx, f)
	if err != nil {
		return decoded{}, err
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	thumb := img
	tw, th := fitEdge(w, h, t.edge)
	if tw < w || th < h {
		thumb = imaging.Resize(img, tw, th, imaging.Lanczos)
	}
	var buf bytes.Buffer
	if err := webp.Encode(&buf, thumb, thumbOptions); err != nil {
		return decoded{}, err
	}
	if err := ctx.Err(); err != nil {
		return decoded{}, err
	}
	return decoded{img: img, thumb: buf.Bytes(), w: w, h: h, tw: tw, th: th}, nil
}

// decodeImage decodes a whole spooled original and turns it upright.
func (t *thumbCache) decodeImage(ctx context.Context, f *os.File) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, err := imaging.Decode(f, imaging.AutoOrientation(true))
	if err != nil {
		return nil, classifyDecodeError(err)
	}
	return img, nil
}

func classifyDecodeError(err error) error {
	var ioErr *os.PathError
	if errors.As(err, &ioErr) {
		return err
	}
	return &invalidImageError{err}
}

var thumbOptions = webp.Options{Quality: 80, Method: 3}

func fitEdge(w, h, edge int) (int, int) {
	if w <= 0 || h <= 0 {
		return edge, edge
	}
	if w >= h {
		if w <= edge {
			return w, h
		}
		return edge, max(1, h*edge/w)
	}
	if h <= edge {
		return w, h
	}
	return max(1, w*edge/h), edge
}

func imageMIME(format string) string {
	switch format {
	case "jpeg", "gif", "png", "webp":
		return "image/" + format
	default:
		return ""
	}
}
