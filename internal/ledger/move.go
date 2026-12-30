package ledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Deposit adds test money to a wallet. It comes from the system wallet, so the
// books still add up to zero.
func (l *Ledger) Deposit(ctx context.Context, key string, wallet, amount int64) (t Transfer, repeated bool, err error) {
	if amount <= 0 {
		return Transfer{}, false, BadAmount
	}
	if wallet == l.systemID {
		return Transfer{}, false, WalletNotFound
	}
	return l.move(ctx, key, l.systemID, wallet, amount)
}

// Transfer moves money between two wallets. repeated is true when the key was
// seen before and this is the first answer again.
func (l *Ledger) Transfer(ctx context.Context, key string, from, to, amount int64) (t Transfer, repeated bool, err error) {
	switch {
	case amount <= 0:
		return Transfer{}, false, BadAmount
	case from == to:
		return Transfer{}, false, SameWallet
	case from == l.systemID || to == l.systemID:
		return Transfer{}, false, WalletNotFound
	}
	return l.move(ctx, key, from, to, amount)
}

// move does everything in one database transaction: either all of it is saved or none of it.
func (l *Ledger) move(ctx context.Context, key string, from, to, amount int64) (Transfer, bool, error) {
	if key == "" || len(key) > 200 || !utf8.ValidString(key) {
		return Transfer{}, false, BadKey
	}
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return Transfer{}, false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) // does nothing after a commit

	// Claim the key first. If another request is using it right now, this INSERT
	// waits until that one finishes, then inserts nothing.
	request := fmt.Sprintf("%d>%d:%d", from, to, amount)
	claimed, err := tx.Exec(ctx,
		`INSERT INTO idempotency_keys (key, request_hash) VALUES ($1, encode(sha256($2::bytea), 'hex'))
		 ON CONFLICT (key) DO NOTHING`, key, []byte(request))
	if err != nil {
		return Transfer{}, false, err
	}
	if claimed.RowsAffected() == 0 {
		return firstAnswer(ctx, tx, key, request)
	}

	t, err := l.write(ctx, tx, from, to, amount)
	var refusal Refusal
	switch {
	case errors.As(err, &refusal):
		// No money moved. Remember the refusal, so a repeat gets it again.
		_, err = tx.Exec(ctx, `UPDATE idempotency_keys SET refusal = $2 WHERE key = $1`, key, string(refusal))
	case err == nil:
		_, err = tx.Exec(ctx, `UPDATE idempotency_keys SET transfer_id = $2 WHERE key = $1`, key, t.ID)
	}
	if err != nil {
		return Transfer{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Transfer{}, false, err
	}
	if refusal != "" {
		return Transfer{}, false, refusal
	}
	return t, false, nil
}

// firstAnswer looks up what happened the first time this key was used.
func firstAnswer(ctx context.Context, tx pgx.Tx, key, request string) (t Transfer, repeated bool, err error) {
	var sameRequest bool
	var transferID *int64
	var refusal *string
	err = tx.QueryRow(ctx,
		`SELECT request_hash = encode(sha256($2::bytea), 'hex'), transfer_id, refusal
		 FROM idempotency_keys WHERE key = $1`, key, []byte(request)).Scan(&sameRequest, &transferID, &refusal)
	switch {
	case err != nil:
		return Transfer{}, false, err
	case !sameRequest:
		return Transfer{}, false, KeyReused
	case refusal != nil:
		return Transfer{}, true, Refusal(*refusal)
	case transferID == nil:
		return Transfer{}, false, fmt.Errorf("key %q has no saved answer", key)
	}
	err = tx.QueryRow(ctx,
		`SELECT id, from_wallet, to_wallet, amount_paise, created_at FROM transfers WHERE id = $1`, *transferID).
		Scan(&t.ID, &t.From, &t.To, &t.AmountPaise, &t.CreatedAt)
	t.CreatedAt = t.CreatedAt.UTC()
	return t, err == nil, err
}

// write locks both wallets, checks the balance, and records the transfer.
func (l *Ledger) write(ctx context.Context, tx pgx.Tx, from, to, amount int64) (Transfer, error) {
	// Always lock in id order. Otherwise A to B and B to A at the same moment
	// could each hold one wallet and wait forever for the other.
	rows, err := tx.Query(ctx,
		`SELECT id, balance_paise FROM wallets WHERE id IN ($1, $2) ORDER BY id FOR UPDATE`, from, to)
	if err != nil {
		return Transfer{}, err
	}
	balance := map[int64]int64{}
	var id, paise int64
	if _, err := pgx.ForEachRow(rows, []any{&id, &paise}, func() error {
		balance[id] = paise
		return nil
	}); err != nil {
		return Transfer{}, err
	}

	switch {
	case len(balance) != 2:
		return Transfer{}, WalletNotFound
	case from != l.systemID && balance[from] < amount:
		return Transfer{}, NotEnoughMoney
	case balance[to] > math.MaxInt64-amount, balance[from] < math.MinInt64+amount:
		return Transfer{}, BalanceTooBig
	}

	t := Transfer{From: from, To: to, AmountPaise: amount}
	err = tx.QueryRow(ctx,
		`INSERT INTO transfers (from_wallet, to_wallet, amount_paise) VALUES ($1, $2, $3) RETURNING id, created_at`,
		from, to, amount).Scan(&t.ID, &t.CreatedAt)
	if err != nil {
		return Transfer{}, err
	}
	t.CreatedAt = t.CreatedAt.UTC()

	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO entries (transfer_id, wallet_id, amount_paise) VALUES ($1, $2, $3), ($1, $4, $5)`,
		t.ID, from, -amount, to, amount)
	batch.Queue(`UPDATE wallets SET balance_paise = balance_paise - $2 WHERE id = $1`, from, amount)
	batch.Queue(`UPDATE wallets SET balance_paise = balance_paise + $2 WHERE id = $1`, to, amount)
	batch.Queue(`INSERT INTO webhook_outbox (transfer_id) VALUES ($1)`, t.ID)
	return t, tx.SendBatch(ctx, batch).Close()
}
