// Command relay runs the OlyTheaterRelay HTTP server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"olytheaterrelay/internal/auth"
	"olytheaterrelay/internal/cache"
	"olytheaterrelay/internal/config"
	"olytheaterrelay/internal/httpapi"
	"olytheaterrelay/internal/imagecache"
	"olytheaterrelay/internal/ratelimit"
	"olytheaterrelay/internal/relay"
	"olytheaterrelay/internal/upstream"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "olytheater-relay:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env-file", "", "path to env file (default: .env, then .dev.vars, if present)")
	flag.Parse()

	if *envFile != "" {
		if err := config.LoadEnvFile(*envFile); err != nil {
			return fmt.Errorf("load env file: %w", err)
		}
	} else {
		_ = config.LoadEnvFile(".env")
		_ = config.LoadEnvFile(".dev.vars")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	jsonCacheDir := filepath.Join(cfg.DataDir, "cache", "json")
	imgCacheDir := filepath.Join(cfg.DataDir, "cache", "images")
	diskDir := ""
	if cfg.KVCacheEnabled {
		diskDir = jsonCacheDir
	}
	store, err := cache.New(cache.Config{
		MemMaxBytes:  cfg.CacheMaxBytes,
		DiskDir:      diskDir,
		DiskMaxBytes: cfg.DiskJSONCacheMaxBytes,
	})
	if err != nil {
		return fmt.Errorf("init json cache: %w", err)
	}
	imgCache, err := imagecache.New(imgCacheDir, cfg.ImageCacheMaxBytes, nil)
	if err != nil {
		return fmt.Errorf("init image cache: %w", err)
	}

	upstreamTimeout := time.Duration(cfg.UpstreamTimeoutSeconds) * time.Second
	up := upstream.New(cfg.TMDBAPIBase, cfg.TMDBImageBase, cfg.TMDBToken, upstreamTimeout)
	relaySvc := relay.New(relay.Config{
		Cache:           store,
		Upstream:        up,
		PersistEnabled:  cfg.KVCacheEnabled,
		UpstreamTimeout: upstreamTimeout,
	})

	keys := []auth.Key{{ID: cfg.SigningKeyIDCurrent, Secret: []byte(cfg.SigningSecretCurrent)}}
	if cfg.SigningSecretPrevious != "" {
		keys = append(keys, auth.Key{ID: cfg.SigningKeyIDPrevious, Secret: []byte(cfg.SigningSecretPrevious)})
	}
	authn := auth.New(auth.Config{
		Keys:           keys,
		MaxSkewSeconds: cfg.MaxTimestampSkewSeconds,
	})

	apiLimiter := ratelimit.New(cfg.RateLimitAPI, cfg.RateLimitWindowSeconds, nil)
	imgLimiter := ratelimit.New(cfg.RateLimitIMG, cfg.RateLimitWindowSeconds, nil)

	api := httpapi.New(httpapi.Config{
		MaxURLLength: cfg.MaxURLLength,
		TrustProxy:   cfg.TrustProxy,
		Auth:         authn,
		APILimiter:   apiLimiter,
		IMGLimiter:   imgLimiter,
		Relay:        relaySvc,
		ImageCache:   imgCache,
		Upstream:     up,
		Logger:       logger,
	})

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server starting",
			"addr", cfg.ListenAddr,
			"environment", cfg.Environment,
			"data_dir", cfg.DataDir,
			"disk_cache_enabled", cfg.KVCacheEnabled,
			"key_id_current", cfg.SigningKeyIDCurrent,
			"key_id_previous", cfg.SigningKeyIDPrevious,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server error: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	logger.Info("server stopped")
	return nil
}
