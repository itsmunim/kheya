package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/metrics"
	"github.com/itsmunim/kheya/internal/server"
	"github.com/itsmunim/kheya/internal/storage"
)

var (
	Version = "dev"
	Commit  = "none"
)

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("kheya", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configSrc := flags.String("config", "", "path to a JSON config file or directory of site configs, or an HTTP(S) URL")
	refresh := flags.Duration("config-refresh", 0, "optional polling interval for config reloads")
	logLevel := flags.String("log-level", "info", "log level: debug, info, warn, error")
	showVersion := flags.Bool("version", false, "print version and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "kheya %s (%s)\n", Version, Commit)
		return 0
	}
	if *configSrc == "" {
		_, _ = fmt.Fprintln(stderr, "kheya: -config is required")
		return 2
	}
	level, err := parseLevel(*logLevel)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kheya: %v\n", err)
		return 2
	}
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))

	snap, err := config.Load(ctx, *configSrc, nil)
	if err != nil {
		logger.Error("load config failed", "error", err.Error())
		return 1
	}
	store, err := storage.NewS3(ctx, snap.Config.Storage)
	if err != nil {
		logger.Error("init storage failed", "error", err.Error())
		return 1
	}
	var diskCache *cache.Cache
	if snap.Config.Cache.Dir != "" {
		diskCache, err = cache.New(snap.Config.Cache.Dir, snap.Config.Cache.MaxBytes, snap.Config.Cache.MaxObjectBytes)
		if err != nil {
			logger.Error("init cache failed", "error", err.Error())
			return 1
		}
	}
	m := metrics.New(Version, Commit)
	loader := func(ctx context.Context) (*config.Snapshot, error) {
		return config.Load(ctx, *configSrc, nil)
	}
	srv, err := server.New(server.Options{
		Snapshot: snap,
		Store:    store,
		Cache:    diskCache,
		Metrics:  m,
		Logger:   logger,
		Loader:   loader,
	})
	if err != nil {
		logger.Error("init server failed", "error", err.Error())
		return 1
	}
	listener, err := net.Listen("tcp", snap.Config.Listen)
	if err != nil {
		logger.Error("listen failed", "addr", snap.Config.Listen, "error", err.Error())
		return 1
	}
	httpServer := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: snap.Config.ReadHeaderTimeout.Duration(),
		IdleTimeout:       snap.Config.IdleTimeout.Duration(),
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	sigCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	serveErr := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	logger.Info("listening", "addr", listener.Addr().String(), "sites", len(snap.Config.Sites))

	var ticker *time.Ticker
	var tick <-chan time.Time
	if *refresh > 0 {
		ticker = time.NewTicker(*refresh)
		defer ticker.Stop()
		tick = ticker.C
	}

	code := 0
loop:
	for {
		select {
		case <-hup:
			if err := srv.Reload(sigCtx); err != nil {
				logger.Error("reload failed", "error", err.Error())
			}
		case <-tick:
			if err := srv.Reload(sigCtx); err != nil {
				logger.Error("reload failed", "error", err.Error())
			}
		case err := <-serveErr:
			if err != nil {
				logger.Error("server error", "error", err.Error())
				code = 1
			}
			break loop
		case <-sigCtx.Done():
			break loop
		}
	}

	logger.Info("shutting down")
	shutdownTimeout := snap.Config.ShutdownTimeout.Duration()
	if latest := srv.Snapshot(); latest != nil {
		shutdownTimeout = latest.Config.ShutdownTimeout.Duration()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "error", err.Error())
		_ = httpServer.Close()
		code = 1
	}
	select {
	case err := <-serveErr:
		if err != nil {
			logger.Error("server error", "error", err.Error())
			code = 1
		}
	case <-time.After(time.Second):
	}
	return code
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid log level %q", s)
	}
}
