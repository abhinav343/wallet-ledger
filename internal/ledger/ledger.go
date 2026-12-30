// Package ledger holds the money rules. Nothing outside it changes a balance.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Refusal is a request the ledger turned down for a reason the caller can act on.
// Any other error means something broke and the request can be tried again.
type Refusal string

func (r Refusal) Error() string { return string(r) }

const (
	BadName        Refusal = "name must be 1 to 100 characters"
	BadAmount      Refusal = "amount_paise must be a whole number above zero"
	BadKey         Refusal = "Idempotency-Key header must be 1 to 200 characters"
	SameWallet     Refusal = "from and to must be different wallets"
	WalletNotFound Refusal = "wallet not found"
	NotEnoughMoney Refusal = "not enough money"
	BalanceTooBig  Refusal = "balance would be too large"
	KeyReused      Refusal = "Idempotency-Key was already used for a different request"
)

type Wallet struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	BalancePaise int64     `json:"balance_paise"`
	CreatedAt    time.Time `json:"created_at"`
}

type Transfer struct {
	ID          int64     `json:"id"`
	From        int64     `json:"from"`
	To          int64     `json:"to"`
	AmountPaise int64     `json:"amount_paise"`
	CreatedAt   time.Time `json:"created_at"`
}

// Entry is one side of a transfer: minus for the sender, plus for the receiver.
type Entry struct {
	ID          int64     `json:"id"`
	TransferID  int64     `json:"transfer_id"`
	OtherWallet int64     `json:"other_wallet"`
	AmountPaise int64     `json:"amount_paise"`
	CreatedAt   time.Time `json:"created_at"`
}

type Ledger struct {
	pool     *pgxpool.Pool
	systemID int64 // where test deposits come from
}

func New(ctx context.Context, pool *pgxpool.Pool) (*Ledger, error) {
	l := &Ledger{pool: pool}
	err := pool.QueryRow(ctx, `SELECT id FROM wallets WHERE is_system`).Scan(&l.systemID)
	if err != nil {
		return nil, fmt.Errorf("find system wallet: %w", err)
	}
	return l, nil
}

func (l *Ledger) CreateWallet(ctx context.Context, name string) (Wallet, error) {
	name = strings.TrimSpace(name)
	// PostgreSQL text can't hold a zero byte.
	if n := utf8.RuneCountInString(name); n < 1 || n > 100 || strings.ContainsRune(name, 0) {
		return Wallet{}, BadName
	}
	w := Wallet{Name: name}
	err := l.pool.QueryRow(ctx,
		`INSERT INTO wallets (name) VALUES ($1) RETURNING id, created_at`, name).Scan(&w.ID, &w.CreatedAt)
	w.CreatedAt = w.CreatedAt.UTC()
	return w, err
}

// Wallet returns one wallet. The system wallet is internal, so it counts as not found.
func (l *Ledger) Wallet(ctx context.Context, id int64) (Wallet, error) {
	var w Wallet
	err := l.pool.QueryRow(ctx,
		`SELECT id, name, balance_paise, created_at FROM wallets WHERE id = $1 AND NOT is_system`, id).
		Scan(&w.ID, &w.Name, &w.BalancePaise, &w.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Wallet{}, WalletNotFound
	}
	w.CreatedAt = w.CreatedAt.UTC()
	return w, err
}

// Entries returns a wallet's history, newest first. Pass the last id you saw as
// before to get the next page, or 0 for the first page.
func (l *Ledger) Entries(ctx context.Context, walletID, before int64, limit int) ([]Entry, error) {
	if _, err := l.Wallet(ctx, walletID); err != nil {
		return nil, err
	}
	if before <= 0 {
		before = math.MaxInt64
	}
	rows, err := l.pool.Query(ctx, `
		SELECT e.id, e.transfer_id, CASE WHEN t.from_wallet = e.wallet_id THEN t.to_wallet ELSE t.from_wallet END,
		       e.amount_paise, t.created_at
		FROM entries e JOIN transfers t ON t.id = e.transfer_id
		WHERE e.wallet_id = $1 AND e.id < $2
		ORDER BY e.id DESC LIMIT $3`, walletID, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) {
		var e Entry
		err := row.Scan(&e.ID, &e.TransferID, &e.OtherWallet, &e.AmountPaise, &e.CreatedAt)
		e.CreatedAt = e.CreatedAt.UTC()
		return e, err
	})
}
