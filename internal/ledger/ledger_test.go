package ledger_test

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhinav343/wallet-ledger/db"
	"github.com/abhinav343/wallet-ledger/internal/ledger"
	"github.com/abhinav343/wallet-ledger/internal/testdb"
)

var ctx = context.Background()

// setup makes a ledger with one wallet for each starting balance. When the test
// ends it checks that the books still balance, whatever the test did.
func setup(t testing.TB, balances ...int64) (*ledger.Ledger, *pgxpool.Pool, []int64) {
	t.Helper()
	pool := testdb.New(t)
	l, err := ledger.New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i, paise := range balances {
		w, err := l.CreateWallet(ctx, fmt.Sprintf("Wallet %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if paise > 0 {
			if _, _, err := l.Deposit(ctx, fmt.Sprintf("setup-%d", i), w.ID, paise); err != nil {
				t.Fatal(err)
			}
		}
		ids = append(ids, w.ID)
	}
	t.Cleanup(func() { checkBooks(t, pool) })
	return l, pool, ids
}

// checkBooks tests the rules that must hold at any moment.
func checkBooks(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	for rule, query := range map[string]string{
		"every transfer has two entries that add to zero": `
			SELECT count(*) FROM (SELECT t.id FROM transfers t LEFT JOIN entries e ON e.transfer_id = t.id
			GROUP BY t.id HAVING count(e.id) <> 2 OR sum(e.amount_paise) <> 0) bad`,
		"every balance equals the sum of its entries": `
			SELECT count(*) FROM (SELECT w.id FROM wallets w LEFT JOIN entries e ON e.wallet_id = w.id
			GROUP BY w.id HAVING w.balance_paise <> coalesce(sum(e.amount_paise), 0)) bad`,
		"no customer wallet is below zero": `SELECT count(*) FROM wallets WHERE balance_paise < 0 AND NOT is_system`,
		"every transfer has one webhook": `
			SELECT count(*) FROM (SELECT t.id FROM transfers t LEFT JOIN webhook_outbox o ON o.transfer_id = t.id
			GROUP BY t.id HAVING count(o.id) <> 1) bad`,
	} {
		if broken := count(t, pool, query); broken != 0 {
			t.Errorf("rule broken in %d rows: %s", broken, rule)
		}
	}
}

func count(t testing.TB, pool *pgxpool.Pool, query string) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantBalance(t testing.TB, l *ledger.Ledger, id, want int64) {
	t.Helper()
	w, err := l.Wallet(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if w.BalancePaise != want {
		t.Errorf("wallet %d has %d paise, want %d", id, w.BalancePaise, want)
	}
}

func TestT01TransferMovesMoney(t *testing.T) {
	l, _, w := setup(t, 10_000, 0)
	got, repeated, err := l.Transfer(ctx, "k", w[0], w[1], 5_000)
	if err != nil || repeated || got.From != w[0] || got.To != w[1] || got.AmountPaise != 5_000 {
		t.Fatalf("got %+v, repeated %v, error %v", got, repeated, err)
	}
	wantBalance(t, l, w[0], 5_000)
	wantBalance(t, l, w[1], 5_000)
}

func TestT02WholeBalance(t *testing.T) {
	l, _, w := setup(t, 10_000, 0)
	if _, _, err := l.Transfer(ctx, "k", w[0], w[1], 10_000); err != nil {
		t.Fatal(err)
	}
	wantBalance(t, l, w[0], 0)
}

func TestT03OnePaisaTooMuch(t *testing.T) {
	l, pool, w := setup(t, 10_000, 0)
	if _, _, err := l.Transfer(ctx, "k", w[0], w[1], 10_001); err != ledger.NotEnoughMoney {
		t.Fatalf("got %v", err)
	}
	wantBalance(t, l, w[0], 10_000)
	wantBalance(t, l, w[1], 0)
	if n := count(t, pool, `SELECT count(*) FROM transfers`); n != 1 { // the deposit
		t.Errorf("%d transfers saved, want 1", n)
	}
}

func TestT08RepeatGetsFirstAnswer(t *testing.T) {
	l, _, w := setup(t, 10_000, 0)
	first, _, err := l.Transfer(ctx, "k", w[0], w[1], 4_000)
	if err != nil {
		t.Fatal(err)
	}
	again, repeated, err := l.Transfer(ctx, "k", w[0], w[1], 4_000)
	if err != nil || !repeated || again != first {
		t.Errorf("got %+v, repeated %v, error %v; first was %+v", again, repeated, err, first)
	}
	wantBalance(t, l, w[1], 4_000)
}

func TestRepeatOfRefusalIsRefusedAgain(t *testing.T) {
	l, _, w := setup(t, 100, 0)
	if _, _, err := l.Transfer(ctx, "k", w[0], w[1], 500); err != ledger.NotEnoughMoney {
		t.Fatalf("got %v", err)
	}
	if _, _, err := l.Deposit(ctx, "top-up", w[0], 1_000); err != nil {
		t.Fatal(err)
	}
	// There is enough money now, but this key was already answered.
	if _, repeated, err := l.Transfer(ctx, "k", w[0], w[1], 500); err != ledger.NotEnoughMoney || !repeated {
		t.Errorf("got %v, repeated %v", err, repeated)
	}
	wantBalance(t, l, w[1], 0)
}

func TestT10KeyReusedForAnotherRequest(t *testing.T) {
	l, _, w := setup(t, 10_000, 0, 0)
	if _, _, err := l.Transfer(ctx, "k", w[0], w[1], 100); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"other amount":   func() error { _, _, err := l.Transfer(ctx, "k", w[0], w[1], 101); return err },
		"other receiver": func() error { _, _, err := l.Transfer(ctx, "k", w[0], w[2], 100); return err },
		"other sender":   func() error { _, _, err := l.Transfer(ctx, "k", w[2], w[1], 100); return err },
		"a deposit":      func() error { _, _, err := l.Deposit(ctx, "k", w[1], 100); return err },
	} {
		if err := try(); err != ledger.KeyReused {
			t.Errorf("%s: got %v", name, err)
		}
	}
	wantBalance(t, l, w[1], 100)
}

// together runs n copies of f, all released at the same moment.
func together(n int, f func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			f(i)
		})
	}
	close(start)
	wg.Wait()
}

func TestT09SameKeyFiftyAtOnce(t *testing.T) {
	l, _, w := setup(t, 100_000, 0)
	var moved, repeats atomic.Int64
	together(50, func(int) {
		_, repeated, err := l.Transfer(ctx, "k", w[0], w[1], 1_000)
		switch {
		case err != nil:
			t.Error(err)
		case repeated:
			repeats.Add(1)
		default:
			moved.Add(1)
		}
	})
	if moved.Load() != 1 || repeats.Load() != 49 {
		t.Errorf("moved %d times, repeated %d times", moved.Load(), repeats.Load())
	}
	wantBalance(t, l, w[1], 1_000)
}

func TestT12ParallelTransfersCannotOverspend(t *testing.T) {
	l, _, w := setup(t, 5_000, 0)
	var worked, refused atomic.Int64
	together(100, func(i int) {
		_, _, err := l.Transfer(ctx, fmt.Sprint("k", i), w[0], w[1], 100)
		switch err {
		case nil:
			worked.Add(1)
		case ledger.NotEnoughMoney:
			refused.Add(1)
		default:
			t.Error(err)
		}
	})
	if worked.Load() != 50 || refused.Load() != 50 {
		t.Errorf("%d worked and %d were refused, want 50 and 50", worked.Load(), refused.Load())
	}
	wantBalance(t, l, w[0], 0)
	wantBalance(t, l, w[1], 5_000)
}

func TestT13OppositeTransfersDoNotDeadlock(t *testing.T) {
	l, _, w := setup(t, 1_000_000, 1_000_000)
	together(400, func(i int) {
		from, to := w[i%2], w[1-i%2]
		if _, _, err := l.Transfer(ctx, fmt.Sprint("k", i), from, to, 100); err != nil {
			t.Error(err)
		}
	})
	wantBalance(t, l, w[0], 1_000_000)
	wantBalance(t, l, w[1], 1_000_000)
}

func TestRefusals(t *testing.T) {
	l, pool, w := setup(t, 1_000, 0)
	var system int64
	if err := pool.QueryRow(ctx, `SELECT id FROM wallets WHERE is_system`).Scan(&system); err != nil {
		t.Fatal(err)
	}
	transfer := func(key string, from, to, amount int64) error {
		_, _, err := l.Transfer(ctx, key, from, to, amount)
		return err
	}
	for _, c := range []struct {
		name string
		got  error
		want ledger.Refusal
	}{
		{"zero", transfer("a", w[0], w[1], 0), ledger.BadAmount},
		{"negative", transfer("b", w[0], w[1], -1), ledger.BadAmount},
		{"smallest number", transfer("c", w[0], w[1], math.MinInt64), ledger.BadAmount},
		{"largest number", transfer("d", w[0], w[1], math.MaxInt64), ledger.NotEnoughMoney},
		{"same wallet", transfer("e", w[0], w[0], 1), ledger.SameWallet},
		{"unknown receiver", transfer("f", w[0], 999, 1), ledger.WalletNotFound},
		{"unknown sender", transfer("g", 999, w[0], 1), ledger.WalletNotFound},
		{"taking from the system wallet", transfer("h", system, w[0], 1), ledger.WalletNotFound},
		{"paying the system wallet", transfer("i", w[0], system, 1), ledger.WalletNotFound},
		{"no key", transfer("", w[0], w[1], 1), ledger.BadKey},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
	if _, err := l.Wallet(ctx, system); err != ledger.WalletNotFound {
		t.Errorf("system wallet is visible: %v", err)
	}
	wantBalance(t, l, w[0], 1_000)
}

func TestBalanceCannotOverflow(t *testing.T) {
	l, _, w := setup(t, math.MaxInt64, 0)
	if _, _, err := l.Deposit(ctx, "one more", w[0], 1); err != ledger.BalanceTooBig {
		t.Errorf("full wallet: got %v", err)
	}
	// The other wallet has room, but the system wallet is as low as a BIGINT allows.
	if _, _, err := l.Deposit(ctx, "lowest", w[1], 2); err != ledger.BalanceTooBig {
		t.Errorf("empty system wallet: got %v", err)
	}
}

func TestCancelledRequestLeavesNothingBehind(t *testing.T) {
	l, pool, w := setup(t, 1_000, 0)
	// Hold the sender's row, so the transfer gets stuck half way.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM wallets WHERE id = $1 FOR UPDATE`, w[0]); err != nil {
		t.Fatal(err)
	}
	impatient, cancel := context.WithCancel(ctx)
	done := make(chan error)
	go func() {
		_, _, err := l.Transfer(impatient, "k", w[0], w[1], 100)
		done <- err
	}()
	const stuck = `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE%'`
	for end := time.Now().Add(5 * time.Second); count(t, pool, stuck) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("transfer worked after the caller went away")
	}
	tx.Rollback(ctx)
	wantBalance(t, l, w[1], 0)
	// The key was not used up, so the caller can safely try again.
	if _, repeated, err := l.Transfer(ctx, "k", w[0], w[1], 100); err != nil || repeated {
		t.Errorf("retry: repeated %v, error %v", repeated, err)
	}
}

func TestEntriesNewestFirstInPages(t *testing.T) {
	l, _, w := setup(t, 1_000, 0)
	for i := range 3 {
		if _, _, err := l.Transfer(ctx, fmt.Sprint(i), w[0], w[1], int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := l.Entries(ctx, w[0], 0, 2)
	if err != nil || len(page) != 2 || page[0].AmountPaise != -3 || page[1].AmountPaise != -2 || page[0].OtherWallet != w[1] {
		t.Fatalf("first page %+v, error %v", page, err)
	}
	page, err = l.Entries(ctx, w[0], page[1].ID, 10)
	if err != nil || len(page) != 2 || page[0].AmountPaise != -1 || page[1].AmountPaise != 1_000 {
		t.Errorf("second page %+v, error %v", page, err)
	}
}

func TestOpeningTwiceKeepsData(t *testing.T) {
	l, pool, w := setup(t, 1_000)
	again, err := db.Open(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	if n := count(t, pool, `SELECT count(*) FROM wallets WHERE is_system`); n != 1 {
		t.Errorf("%d system wallets", n)
	}
	wantBalance(t, l, w[0], 1_000)
}

// Each parallel worker has its own pair of wallets, so this measures the service
// and not the queue for one wallet.
func BenchmarkTransfer(b *testing.B) {
	balances := make([]int64, 64)
	for i := range balances {
		balances[i] = 1_000_000_000
	}
	l, _, w := setup(b, balances...)
	var worker, n atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(worker.Add(2)-2) % len(w)
		for pb.Next() {
			if _, _, err := l.Transfer(ctx, fmt.Sprint("bench-", n.Add(1)), w[i], w[i+1], 1); err != nil {
				b.Error(err)
			}
		}
	})
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "transfers/s")
}
