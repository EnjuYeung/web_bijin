package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/disintegration/imaging"
	"github.com/gen2brain/webp"
)

// Random wallpapers: besides its thumbnail, every displayable photo except a
// GIF is kept as a screen-sized WebP that other websites may use as a
// background through the public /v1/backgrounds/random API. Profiles, the
// square rule and the URL shapes are those nas-background served before it
// was merged in here, so the sites using it keep working.

type wallProfile struct {
	Name        string
	Orientation string
	W, H        int
}

var wallProfiles = []wallProfile{
	{Name: "desktop-3840", Orientation: "landscape", W: 3840, H: 2160},
	{Name: "mobile-1440", Orientation: "portrait", W: 1440, H: 2560},
}

// Quality 80 and method 4 are the Sharp settings nas-background used.
var wallOptions = webp.Options{Quality: 80, Method: 4}

// wallOrientation counts shapes within 10% of square as square; those get
// both profiles.
func wallOrientation(w, h int) string {
	ratio := float64(w) / float64(h)
	switch {
	case ratio >= 0.9 && ratio <= 1.1:
		return "square"
	case w > h:
		return "landscape"
	}
	return "portrait"
}

func wallProfilesFor(w, h int) []wallProfile {
	orientation := wallOrientation(w, h)
	var out []wallProfile
	for _, p := range wallProfiles {
		if orientation == "square" || p.Orientation == orientation {
			out = append(out, p)
		}
	}
	return out
}

// fitInside scales w×h into the box without enlarging, rounding like Sharp.
func fitInside(w, h, boxW, boxH int) (int, int) {
	if w <= boxW && h <= boxH {
		return w, h
	}
	if float64(w)/float64(h) > float64(boxW)/float64(boxH) {
		return boxW, max(1, int(math.Round(float64(h)*float64(boxW)/float64(w))))
	}
	return max(1, int(math.Round(float64(w)*float64(boxH)/float64(h)))), boxH
}

// wantsWallpaper leaves out GIFs, which are mostly animations.
func wantsWallpaper(rel string) bool {
	return isImageName(rel) && !strings.EqualFold(path.Ext(rel), ".gif")
}

func (p photo) wantsWallpaper() bool {
	if p.MIME != "" {
		return p.MIME != "image/gif"
	}
	return wantsWallpaper(p.RelPath)
}

func (t *thumbCache) openWallpaper(v wallpaper) (*os.File, error) {
	if v.File == "" {
		return t.files.open(derivative{sha: v.SHA256, w: v.Width, h: v.Height, bytes: v.Bytes})
	}
	if filepath.Base(v.File) != v.File {
		return nil, fmt.Errorf("invalid legacy wallpaper path")
	}
	f, err := os.Open(filepath.Join(t.wallDir, v.File))
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && info.Mode().IsRegular() && info.Size() == v.Bytes {
		return f, nil
	}
	f.Close()
	return nil, fmt.Errorf("invalid legacy wallpaper file")
}

func (t *thumbCache) wallpaperReady(v wallpaper) bool {
	f, err := t.openWallpaper(v)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// wallpaper is one stored wallpaper of a photo version.
type wallpaper struct {
	PhotoID       int64
	Profile       string
	SourceVersion string
	Orientation   string
	Width, Height int
	Bytes         int64
	SHA256        string
	Color         string
	File          string
	// PhotoW and PhotoH are the photo's own size, for the JSON answer.
	PhotoW, PhotoH int
}

// mediaPath is the public, immutable URL path; it changes with the content.
func (w wallpaper) mediaPath() string {
	return "/media/sha256/" + w.SHA256[:2] + "/" + w.SHA256 + ".webp"
}

func wallFile(p photo, profile string) string {
	return fmt.Sprintf("%d-%s-%s.webp", p.ID, photoVersion(p), profile)
}

func (p *photoProcessor) wallpapersReady(target photo) (bool, error) {
	missing, err := p.missingWallpapers(target)
	return len(missing) == 0 && err == nil, err
}

// Only broken or missing specifications need encoding. A working companion
// variant keeps its hash even if encoding settings have changed.
func (p *photoProcessor) missingWallpapers(target photo) ([]wallProfile, error) {
	if target.Broken || !target.wantsWallpaper() {
		return nil, nil
	}
	rows, err := p.store.wallpapersOf(target.ID)
	if err != nil {
		return nil, err
	}
	have := make(map[string]wallpaper, len(rows))
	for _, r := range rows {
		have[r.Profile] = r
	}
	var missing []wallProfile
	for _, prof := range wallProfilesFor(target.Width, target.Height) {
		r, ok := have[prof.Name]
		if !ok || r.SourceVersion != target.SourceVersion || !p.thumbs.wallpaperReady(r) {
			missing = append(missing, prof)
		}
	}
	return missing, nil
}

func (p *photoProcessor) saveWallpapers(ctx context.Context, target photo, img image.Image) error {
	missing, err := p.missingWallpapers(target)
	if err != nil || len(missing) == 0 {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	made, err := encodeWallpapers(ctx, img, missing)
	if err != nil {
		return err
	}
	return p.commitWallpapers(ctx, target, made)
}

// madeWallpaper is one encoded profile, not saved yet.
type madeWallpaper struct {
	profile, orientation, color string
	w, h                        int
	webp                        []byte
}

// encodeWallpapers makes the profiles the image's shape needs.
func encodeWallpapers(ctx context.Context, img image.Image, profiles []wallProfile) ([]madeWallpaper, error) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	orientation := wallOrientation(w, h)
	var made []madeWallpaper
	color := ""
	for _, prof := range profiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ww, wh := fitInside(w, h, prof.W, prof.H)
		out := img
		if ww != w || wh != h {
			out = imaging.Resize(img, ww, wh, imaging.Lanczos)
		}
		var buf bytes.Buffer
		if err := webp.Encode(&buf, out, wallOptions); err != nil {
			return nil, fmt.Errorf("encode wallpaper: %w", err)
		}
		if color == "" {
			px := imaging.Resize(out, 1, 1, imaging.Box).Pix
			color = fmt.Sprintf("#%02x%02x%02x", px[0], px[1], px[2])
		}
		made = append(made, madeWallpaper{profile: prof.Name, orientation: orientation, color: color, w: ww, h: wh, webp: buf.Bytes()})
	}
	// Encoding cannot be interrupted, so a late finish is caught here.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return made, nil
}

// commitWallpapers writes the files, checks the source still has the photo's
// version and replaces the photo's rows; files of earlier versions go
// afterwards. Caller holds the photo's key lock.
func (p *photoProcessor) commitWallpapers(ctx context.Context, target photo, made []madeWallpaper) error {
	if err := p.validate(ctx, sourceObject{Key: target.sourceKey(), Version: target.SourceVersion, Size: target.Size}); err != nil {
		return err
	}
	for _, m := range made {
		if err := p.thumbs.files.publish(m.webp, m.w, m.h, func(d derivative) error {
			return p.store.bindWallpaper(target, m, d)
		}); err != nil {
			return err
		}
	}
	return nil
}
