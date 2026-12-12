package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// wallpapersReady reports whether a photo version has all its wallpapers.
func (p *photoProcessor) wallpapersReady(target photo) (bool, error) {
	if target.Broken || !wantsWallpaper(target.RelPath) {
		return true, nil
	}
	rows, err := p.store.wallpapersOf(target.ID)
	if err != nil {
		return false, err
	}
	want := wallProfilesFor(target.Width, target.Height)
	if len(rows) != len(want) {
		return false, nil
	}
	have := make(map[string]wallpaper, len(rows))
	for _, r := range rows {
		have[r.Profile] = r
	}
	for _, prof := range want {
		r, ok := have[prof.Name]
		if !ok || r.SourceVersion != target.SourceVersion || r.File != wallFile(target, prof.Name) {
			return false, nil
		}
		if info, err := os.Stat(filepath.Join(p.thumbs.wallDir, r.File)); err != nil || !info.Mode().IsRegular() {
			return false, nil
		}
	}
	return true, nil
}

// saveWallpapers encodes the wallpapers of a committed photo version from its
// decoded image and replaces the photo's rows; files of earlier versions go
// afterwards. Caller holds the photo's key lock and a generation slot.
func (p *photoProcessor) saveWallpapers(ctx context.Context, target photo, img image.Image) error {
	if !wantsWallpaper(target.RelPath) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, imageReadTimeout)
	defer cancel()
	dir := p.thumbs.wallDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	orientation := wallOrientation(w, h)
	var rows []wallpaper
	keep := map[string]bool{}
	color := ""
	for _, prof := range wallProfilesFor(w, h) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ww, wh := fitInside(w, h, prof.W, prof.H)
		out := img
		if ww != w || wh != h {
			out = imaging.Resize(img, ww, wh, imaging.Lanczos)
		}
		var buf bytes.Buffer
		if err := webp.Encode(&buf, out, wallOptions); err != nil {
			return fmt.Errorf("encode wallpaper: %w", err)
		}
		if color == "" {
			px := imaging.Resize(out, 1, 1, imaging.Box).Pix
			color = fmt.Sprintf("#%02x%02x%02x", px[0], px[1], px[2])
		}
		file := wallFile(target, prof.Name)
		if err := writeFileAtomic(filepath.Join(dir, file), buf.Bytes()); err != nil {
			return err
		}
		keep[file] = true
		sum := sha256.Sum256(buf.Bytes())
		rows = append(rows, wallpaper{PhotoID: target.ID, Profile: prof.Name, SourceVersion: target.SourceVersion, Orientation: orientation,
			Width: ww, Height: wh, Bytes: int64(buf.Len()), SHA256: hex.EncodeToString(sum[:]), Color: color, File: file})
	}
	// Encoding cannot be interrupted, so a late finish is caught here.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.validate(ctx, sourceObject{Key: target.sourceKey(), Version: target.SourceVersion}); err != nil {
		return err
	}
	if err := p.store.replaceWallpapers(target.ID, rows); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("%d-*.webp", target.ID)))
	for _, f := range old {
		if !keep[filepath.Base(f)] {
			_ = os.Remove(f)
		}
	}
	return nil
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
