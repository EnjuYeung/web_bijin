package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type localPhotoSource struct {
	root string
}

func (s *localPhotoSource) Walk(ctx context.Context, visit func(sourceObject) error) error {
	st, err := os.Stat(s.root)
	if err != nil {
		return fmt.Errorf("photos dir: %w", err)
	}
	if !st.IsDir() {
		return fmt.Errorf("photos dir is not a directory: %s", s.root)
	}
	return filepath.WalkDir(s.root, func(filePath string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if name != "." && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !isImageName(name) {
			return nil
		}
		rel, err := filepath.Rel(s.root, filePath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if hiddenRel(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return visit(sourceObject{
			Key:     rel,
			RelPath: rel,
			Size:    info.Size(),
			Mtime:   info.ModTime(),
			Version: fmt.Sprintf("local:%d:%d", info.Size(), info.ModTime().UnixNano()),
		})
	})
}

func (s *localPhotoSource) Open(_ context.Context, rel string) (readSeekCloser, error) {
	full, err := safeRelPath(s.root, filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	return os.Open(full)
}

func localObject(rel string, info os.FileInfo) sourceObject {
	return sourceObject{Key: rel, RelPath: rel, Size: info.Size(), Mtime: info.ModTime(),
		Version: fmt.Sprintf("local:%d:%d", info.Size(), info.ModTime().UnixNano())}
}

func (s *localPhotoSource) Stat(ctx context.Context, rel string) (sourceObject, error) {
	if err := ctx.Err(); err != nil {
		return sourceObject{}, err
	}
	full, err := safeRelPath(s.root, filepath.FromSlash(rel))
	if err != nil {
		return sourceObject{}, err
	}
	info, err := os.Stat(full)
	if err != nil {
		// A file is only gone while its folder is still there: an unmounted
		// photo folder says nothing about the photos in it.
		if errors.Is(err, os.ErrNotExist) {
			if root, rootErr := os.Stat(s.root); rootErr != nil || !root.IsDir() {
				return sourceObject{}, fmt.Errorf("%w: photo folder unavailable", errSourceUnconfirmed)
			}
		}
		return sourceObject{}, err
	}
	if !info.Mode().IsRegular() {
		return sourceObject{}, fmt.Errorf("photo is not a regular file")
	}
	return localObject(rel, info), nil
}

func (s *localPhotoSource) OpenVersion(ctx context.Context, object sourceObject) (readSeekCloser, error) {
	file, err := s.Open(ctx, object.RelPath)
	if err != nil {
		return nil, err
	}
	info, err := file.(*os.File).Stat()
	if err == nil && localObject(object.RelPath, info).Version != object.Version {
		err = errSourceChanged
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func safeRelPath(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("bad path")
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("bad path")
	}
	full := filepath.Join(root, clean)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	sep := string(filepath.Separator)
	if absFull != absRoot && !strings.HasPrefix(absFull, absRoot+sep) {
		return "", fmt.Errorf("outside root")
	}
	return absFull, nil
}
