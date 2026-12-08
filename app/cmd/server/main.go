// Command server runs one pricing replica.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"promoengine/internal/api"
	"promoengine/internal/engine"
	"promoengine/internal/service"
	"promoengine/internal/store"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	host, _ := os.Hostname()
	replica := env("REPLICA_ID", host)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, env("DATABASE_URL", "postgres://promo:promo@localhost:5432/promo?sslmode=disable"))
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	defer st.Pool.Close()

	opts := engine.DefaultOptions
	opts.NodeBudget = envInt("NODE_BUDGET", opts.NodeBudget)
	cfg := service.Config{
		Replica:     replica,
		OrderHold:   time.Duration(envInt("ORDER_HOLD_SECONDS", 900)) * time.Second,
		QuoteTTL:    time.Duration(envInt("QUOTE_TTL_SECONDS", 900)) * time.Second,
		Engine:      opts,
		PublishWait: 5 * time.Second,
	}
	reg := service.NewRegistry(st, replica, log)
	if err := reg.Refresh(ctx); err != nil {
		log.Warn("initial rule set load", "err", err)
	}
	go reg.Watch(ctx)
	svc := service.New(st, reg, cfg, log)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				svc.ExpireHolds(ctx)
			}
		}
	}()

	srv := &http.Server{
		Addr:              ":" + env("PORT", "8080"),
		Handler:           api.New(svc, reg, st, replica, log).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx) //nolint:errcheck
	}()
	log.Info("listening", "addr", srv.Addr, "replica", replica)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
