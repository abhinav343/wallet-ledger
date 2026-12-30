// Command wallet-ledger runs the payment service.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/abhinav343/wallet-ledger/db"
	"github.com/abhinav343/wallet-ledger/internal/api"
	"github.com/abhinav343/wallet-ledger/internal/ledger"
	"github.com/abhinav343/wallet-ledger/internal/webhook"
)

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	// ctx is cancelled by Ctrl+C or by docker stop.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer pool.Close()
	l, err := ledger.New(ctx, pool)
	if err != nil {
		return err
	}

	var background sync.WaitGroup
	if url := os.Getenv("WEBHOOK_URL"); url != "" {
		secret := os.Getenv("WEBHOOK_SECRET")
		if secret == "" {
			return errors.New("WEBHOOK_URL needs a WEBHOOK_SECRET")
		}
		sender := &webhook.Sender{
			Pool: pool, URL: url, Secret: []byte(secret), Workers: 4,
			Poll: time.Second, Timeout: 5 * time.Second, Backoff: 2 * time.Second, MaxAttempts: 10,
		}
		background.Go(func() { sender.Run(ctx) })
	}

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	server := &http.Server{
		Addr: addr, Handler: api.New(l),
		ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: time.Minute,
	}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	slog.Info("listening", "address", addr)

	select {
	case err := <-failed:
		stop()
		background.Wait()
		return err
	case <-ctx.Done():
	}

	// Finish the requests and webhooks already under way before closing the database.
	slog.Info("stopping")
	wait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = server.Shutdown(wait)
	background.Wait()
	return err
}
