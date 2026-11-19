// Command hookrelay runs the webhook delivery service: the HTTP API, the
// landing page and dashboard, and the delivery workers, in one process.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/api"
	"github.com/martonbarni-a11y/hookrelay/internal/config"
	"github.com/martonbarni-a11y/hookrelay/internal/delivery"
	"github.com/martonbarni-a11y/hookrelay/internal/store"
	"github.com/martonbarni-a11y/hookrelay/web"
)

func main() {
	if err := run(); err != nil {
		slog.Error("hookrelay stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	var handler slog.Handler = slog.NewJSONHandler(os.Stdout, nil)
	if cfg.LogFormat == "text" {
		handler = slog.NewTextHandler(os.Stdout, nil)
	}
	log := slog.New(handler)
	slog.SetDefault(log)

	// Cancelled on Ctrl-C or SIGTERM (what Docker and Kubernetes send).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var st store.Store
	if cfg.DatabaseURL != "" {
		pg, err := store.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer pg.Close()
		st = pg
		log.Info("using postgres store")
	} else {
		st = store.NewMemory()
		log.Warn("HOOKRELAY_DATABASE_URL is not set; using the in-memory store, which loses all data on restart")
	}

	if cfg.APIKey == "" {
		cfg.APIKey = store.NewID("dev")
		log.Warn("HOOKRELAY_API_KEY is not set; generated a temporary key for this run", "api_key", cfg.APIKey)
	}

	worker := delivery.NewWorker(st, delivery.Options{
		Concurrency:    cfg.Workers,
		PollInterval:   cfg.PollInterval,
		MaxAttempts:    cfg.MaxAttempts,
		RequestTimeout: cfg.RequestTimeout,
		Backoff:        delivery.Backoff{Base: cfg.RetryBase, Max: cfg.RetryMax},
	}, log)

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: api.New(api.Options{
			Store:  st,
			APIKey: cfg.APIKey,
			Logger: log,
			Notify: worker.Notify,
			Static: web.FS,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.Run(ctx)
	}()

	serverErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "workers", cfg.Workers)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-serverErr:
		stop()
		<-workerDone
		return err
	}

	// Stop accepting requests, let in-flight ones finish, then wait for the
	// workers to finish the deliveries they already started.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown", "err", err)
	}
	select {
	case <-workerDone:
	case <-shutdownCtx.Done():
		return errors.New("timed out waiting for in-flight deliveries")
	}
	log.Info("stopped cleanly")
	return nil
}
