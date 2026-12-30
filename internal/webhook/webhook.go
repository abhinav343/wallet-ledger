// Package webhook tells another service about each transfer.
//
// Transfers put a row in the webhook_outbox table. One goroutine reads that table
// and hands rows to a pool of workers over a channel. Every webhook is sent at
// least once; after a crash it can be sent twice, so receivers should ignore an
// event_id they have already seen.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Sender struct {
	Pool        *pgxpool.Pool
	URL         string
	Secret      []byte        // signs each body, so the receiver knows it came from here
	Workers     int           // how many are sent at the same time
	Poll        time.Duration // how often to look for new rows when there is nothing to do
	Timeout     time.Duration // longest one send may take
	Backoff     time.Duration // wait after the first failure; doubles each time
	MaxAttempts int           // give up after this many
}

type event struct {
	ID          int64     `json:"event_id"`
	TransferID  int64     `json:"transfer_id"`
	From        int64     `json:"from"`
	To          int64     `json:"to"`
	AmountPaise int64     `json:"amount_paise"`
	CreatedAt   time.Time `json:"created_at"`
	attempt     int
}

// Run sends webhooks until ctx is cancelled. It then takes no new rows, finishes
// the ones it already has, and returns.
func (s *Sender) Run(ctx context.Context) {
	jobs := make(chan event)
	var workers sync.WaitGroup
	for range s.Workers {
		workers.Go(func() {
			for e := range jobs {
				s.deliver(context.WithoutCancel(ctx), e)
			}
		})
	}

	for ctx.Err() == nil {
		events, err := s.claim(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("read webhook outbox", "error", err)
		}
		for _, e := range events {
			jobs <- e
		}
		if len(events) == s.Workers {
			continue // there may be more waiting
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.Poll):
		}
	}
	close(jobs)
	workers.Wait()
}

// claim takes up to one row per worker. Setting next_try_at now means that if the
// service dies while sending, the row comes back by itself. SKIP LOCKED lets two
// copies of the service share the table without taking the same row.
func (s *Sender) claim(ctx context.Context) ([]event, error) {
	rows, err := s.Pool.Query(ctx, `
		UPDATE webhook_outbox o SET attempts = attempts + 1, next_try_at = now() + $2
		FROM transfers t
		WHERE t.id = o.transfer_id AND o.id IN (
			SELECT id FROM webhook_outbox
			WHERE delivered_at IS NULL AND next_try_at <= now() AND attempts < $3
			ORDER BY next_try_at LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING o.id, t.id, t.from_wallet, t.to_wallet, t.amount_paise, t.created_at, o.attempts`,
		s.Workers, 3*s.Timeout, s.MaxAttempts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (event, error) {
		var e event
		err := row.Scan(&e.ID, &e.TransferID, &e.From, &e.To, &e.AmountPaise, &e.CreatedAt, &e.attempt)
		e.CreatedAt = e.CreatedAt.UTC()
		return e, err
	})
}

func (s *Sender) deliver(ctx context.Context, e event) {
	sendErr := s.send(ctx, e)
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	var err error
	if sendErr == nil {
		_, err = s.Pool.Exec(ctx,
			`UPDATE webhook_outbox SET delivered_at = now(), last_error = NULL WHERE id = $1`, e.ID)
	} else {
		wait := s.Backoff << (e.attempt - 1)
		slog.Warn("webhook failed", "event", e.ID, "attempt", e.attempt, "error", sendErr)
		_, err = s.Pool.Exec(ctx,
			`UPDATE webhook_outbox SET next_try_at = now() + $2, last_error = $3 WHERE id = $1`,
			e.ID, wait, sendErr.Error())
	}
	if err != nil {
		slog.Error("save webhook result", "event", e.ID, "error", err)
	}
}

func (s *Sender) send(ctx context.Context, e event) error {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", Sign(s.Secret, body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("receiver answered %d", resp.StatusCode)
	}
	return nil
}

// Sign returns the HMAC-SHA256 of body in hex.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
