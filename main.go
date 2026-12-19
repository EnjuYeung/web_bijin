package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "two-step":
			os.Exit(twoStepCommand())
		case "migrate-images", "gc-images-dry-run", "export-legacy-images":
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			err := runImageMaintenance(ctx, os.Args[1])
			stop()
			if err != nil {
				slog.Error("image maintenance", "err", err)
				os.Exit(1)
			}
			return
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := loadConfig()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		slog.Error("data dir", "dir", cfg.DataDir, "err", err)
		os.Exit(1)
	}

	lock, err := lockData(cfg.DataDir)
	if err != nil {
		slog.Error("lock data directory", "err", err)
		os.Exit(1)
	}
	defer lock.Close()
	st, err := openStore(cfg.DBPath())
	if err != nil {
		slog.Error("sqlite", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	var local int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM photos WHERE instr(rel_path,?)<>1", sourceKeyRoot).Scan(&local); err != nil || local != 0 {
		slog.Error("photo index must be migrated to S3 before startup", "local_photos", local, "err", err)
		os.Exit(1)
	}
	var unmapped int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM photos WHERE (storage_id=0 OR object_key='') AND " + visiblePhotos).Scan(&unmapped); err != nil || unmapped != 0 {
		slog.Error("run migrate-images with the service stopped", "unmapped_photos", unmapped, "err", err)
		os.Exit(1)
	}
	sources := newSourceSet(nil)
	storages, err := st.listStorages()
	if err != nil {
		slog.Error("storages", "err", err)
		os.Exit(1)
	}
	sources.useStorages(storages)
	thumbs := newThumbCache(cfg.ThumbDir(), cfg.WallDir(), sources, cfg.ThumbWorkers)
	thumbs.clearSpool()
	scanner := newScanner(cfg, st, thumbs, sources)

	key, err := loadSessionKey(cfg.DataDir)
	if err != nil {
		slog.Error("session key", "err", err)
		os.Exit(1)
	}
	gate := newAuthGate(cfg.AuthUser, cfg.AuthPass, cfg.TwoStepKey, key)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	scanner.photos.repairCtx = ctx

	servers := []*http.Server{{
		Addr:              cfg.Listen,
		Handler:           newRouter(st, scanner, thumbs, sources, cfg.TZ, gate),
		ReadHeaderTimeout: 10 * time.Second,
	}}
	if cfg.EventsListen != "" {
		hub := newEventHub(ctx, cfg.EventsToken, scanner)
		servers = append(servers, &http.Server{Addr: cfg.EventsListen, Handler: hub.handler(), ReadHeaderTimeout: 10 * time.Second})
	}

	go scanner.loop(ctx)
	go scanner.photos.collectDerivatives(ctx, os.Getenv("BIJIN_GC") != "apply")
	go scanner.photos.learnMissingFormats(ctx)
	go scanner.photos.recoverRejected(ctx, filepath.Join(cfg.DataDir, "retry-photos.json"))

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			errCh <- srv.ListenAndServe()
		}()
	}
	slog.Info("listen", "addr", cfg.Listen, "events", cfg.EventsListen, "workers", cfg.ThumbWorkers,
		"scanEvery", cfg.ScanEvery.String(), "storages", len(storages), "data", cfg.DataDir,
		"twoStep", len(cfg.TwoStepKey) > 0)

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("http", "err", err)
			os.Exit(1)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Error("shutdown", "err", err)
		}
	}
}

// twoStepCommand runs `bijin two-step` for scripts/two-step.sh inside the
// running container: a new secret, confirmed with one code from the app.
func twoStepCommand() int {
	secret, err := newTwoStepSecret()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return runTwoStepSetup(os.Stdin, os.Stdout, os.Stderr, secret, strings.TrimSpace(os.Getenv("AUTH_USER")), time.Now)
}

func lockData(data string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(data, ".bijin.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another Bijin process is using this data directory: %w", err)
	}
	return f, nil
}
