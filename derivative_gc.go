package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

func (p *photoProcessor) collectDerivatives(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			p.cleanDerivatives(ctx, now)
		}
	}
}

// cleanDerivatives is the daily run. It deletes the thumbnails and wallpapers no
// photo has used for the retention period, then audits one shard of the rest.
// Originals stay in the object storage and are never touched.
func (p *photoProcessor) cleanDerivatives(ctx context.Context, now time.Time) {
	n, err := p.thumbs.collectUnused(ctx, p.store, now, false)
	service.add(func(t *serviceTotals) {
		t.Collected += int64(n)
		if err != nil {
			t.CollectFailures++
		}
	})
	if err != nil {
		slog.Warn("derivative GC failed", "removed", n, "error_type", fmt.Sprintf("%T", err))
	} else {
		slog.Info("derivative GC", "removed", n)
	}
	if err := p.auditDerivatives(ctx, now); err != nil {
		slog.Warn("derivative audit failed", "error_type", fmt.Sprintf("%T", err))
	}
}

// collectUnused deletes every thumbnail and wallpaper file no photo uses, or
// only counts them. The second result tells why it stopped early.
func (t *thumbCache) collectUnused(ctx context.Context, s *store, now time.Time, dryRun bool) (int, error) {
	n, err := t.files.collect(ctx, s, now, dryRun)
	if err != nil {
		return n, err
	}
	old, err := t.collectOldFormat(ctx, s, dryRun)
	return n + old, err
}

// Files made before 2026-12-19 are named after their photo's id and version.
var oldFormatName = regexp.MustCompile(`^([0-9]+-[0-9a-f]{24})(?:\.jpg|-(?:desktop-3840|mobile-1440)\.webp)$`)

// collectOldFormat deletes old-format files whose photo is gone or has new
// content. Nothing is added to these directories any more and only the photo's
// row leads to a file there, so there is no retention period to wait for.
func (t *thumbCache) collectOldFormat(ctx context.Context, s *store, dryRun bool) (int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,size,mtime_unix,source_version FROM photos")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := map[string]bool{}
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.ID, &p.Size, &p.MtimeUnix, &p.SourceVersion); err != nil {
			return 0, err
		}
		used[fmt.Sprintf("%d-%s", p.ID, photoVersion(p))] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, dir := range []string{t.dir, t.wallDir} {
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			return n, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return n, err
			}
			name := oldFormatName.FindStringSubmatch(entry.Name())
			if name == nil || used[name[1]] || !entry.Type().IsRegular() {
				continue
			}
			if !dryRun {
				if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
					return n, err
				}
			}
			n++
		}
	}
	return n, nil
}

// Audit a rotating subset rather than putting a full digest read on every hit.
func (p *photoProcessor) auditDerivatives(ctx context.Context, now time.Time) error {
	shard := fmt.Sprintf("%02x", now.Unix()/86400%256)
	rows, err := p.store.db.QueryContext(ctx, "SELECT sha256 FROM objects WHERE unreferenced_at IS NULL AND substr(sha256,1,2)=?", shard)
	if err != nil {
		return err
	}
	var hashes []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			rows.Close()
			return err
		}
		if wallSHA.MatchString(sha) {
			hashes = append(hashes, sha)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	files := p.thumbs.files
	invalid := 0
	for _, sha := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		unlock := files.lock(sha)
		path := files.path(sha)
		got, err := digestFile(path)
		bad := err != nil || got != sha
		if bad && err == nil {
			// Keep the damaged bytes away from the immutable address.
			err = os.Remove(path)
			if err != nil && !os.IsNotExist(err) {
				unlock()
				return err
			}
		}
		unlock()
		if bad {
			invalid++
			for _, private := range []bool{false, true} {
				owners, err := p.store.derivativeOwners(sha, private)
				if err != nil {
					return err
				}
				for _, owner := range owners {
					p.repair(owner.ID)
				}
			}
		}
	}
	slog.Info("derivative audit", "checked", len(hashes), "invalid", invalid)
	return nil
}
