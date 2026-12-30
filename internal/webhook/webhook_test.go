package webhook_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhinav343/wallet-ledger/internal/ledger"
	"github.com/abhinav343/wallet-ledger/internal/testdb"
	"github.com/abhinav343/wallet-ledger/internal/webhook"
)

var secret = []byte("test secret")

// receiver counts how often each event arrives and lets the test decide the answer.
type receiver struct {
	*httptest.Server
	mu    sync.Mutex
	seen  map[int64]int
	total int
}

func newReceiver(t *testing.T, answer func(n int) int) *receiver {
	r := &receiver{seen: map[int64]int{}}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if req.Header.Get("X-Signature") != webhook.Sign(secret, body) {
			t.Error("wrong signature")
		}
		var e struct {
			ID int64 `json:"event_id"`
		}
		if err := json.Unmarshal(body, &e); err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		r.seen[e.ID]++
		r.total++
		n := r.total
		r.mu.Unlock()
		w.WriteHeader(answer(n))
	}))
	t.Cleanup(r.Close)
	return r
}

// setup makes n webhooks that are waiting to be sent.
func setup(t *testing.T, n int) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool := testdb.New(t)
	l, err := ledger.New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	w, err := l.CreateWallet(ctx, "Asha")
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, _, err := l.Deposit(ctx, fmt.Sprint(i), w.ID, 100); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

func sender(pool *pgxpool.Pool, url string) *webhook.Sender {
	return &webhook.Sender{Pool: pool, URL: url, Secret: secret, Workers: 4, Poll: 10 * time.Millisecond,
		Timeout: 2 * time.Second, Backoff: 20 * time.Millisecond, MaxAttempts: 5}
}

// run starts the senders and returns a function that stops them and waits.
func run(senders ...*webhook.Sender) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, s := range senders {
		wg.Go(func() { s.Run(ctx) })
	}
	return func() { cancel(); wg.Wait() }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func count(t *testing.T, pool *pgxpool.Pool, where string) (n int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT count(*) FROM webhook_outbox WHERE `+where).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestT14ThirdTryIsDelivered(t *testing.T) {
	pool := setup(t, 1)
	r := newReceiver(t, func(n int) int {
		if n <= 2 {
			return 500
		}
		return 200
	})
	stop := run(sender(pool, r.URL))
	eventually(t, "delivered", func() bool { return count(t, pool, `delivered_at IS NOT NULL`) == 1 })
	stop()
	if count(t, pool, `attempts = 3 AND last_error IS NULL`) != 1 || r.total != 3 {
		t.Errorf("receiver was called %d times", r.total)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	pool := setup(t, 1)
	r := newReceiver(t, func(int) int { return 503 })
	s := sender(pool, r.URL)
	s.MaxAttempts = 3
	stop := run(s)
	eventually(t, "third failure", func() bool { return count(t, pool, `attempts = 3 AND last_error IS NOT NULL`) == 1 })
	time.Sleep(200 * time.Millisecond) // longer than the next wait would be
	stop()
	if r.total != 3 || count(t, pool, `delivered_at IS NULL AND last_error = 'receiver answered 503'`) != 1 {
		t.Errorf("receiver was called %d times", r.total)
	}
}

func TestTwoCopiesOfTheServiceSendEachEventOnce(t *testing.T) {
	pool := setup(t, 60)
	r := newReceiver(t, func(int) int { return 204 })
	stop := run(sender(pool, r.URL), sender(pool, r.URL))
	eventually(t, "all delivered", func() bool { return count(t, pool, `delivered_at IS NULL`) == 0 })
	stop()
	if len(r.seen) != 60 || r.total != 60 {
		t.Errorf("%d events in %d calls, want 60 in 60", len(r.seen), r.total)
	}
}

func TestT15StoppingFinishesTheSend(t *testing.T) {
	pool := setup(t, 1)
	arrived, letGo := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(letGo) })
	r := newReceiver(t, func(int) int {
		close(arrived)
		<-letGo
		return 200
	})
	t.Cleanup(release) // runs before the receiver closes, even if the test fails
	stop := run(sender(pool, r.URL))
	<-arrived
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stopped while a webhook was still being sent")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	<-stopped
	if count(t, pool, `delivered_at IS NOT NULL AND attempts = 1`) != 1 {
		t.Error("the send was not recorded")
	}
}

func TestT15CrashedSendIsTriedAgain(t *testing.T) {
	pool := setup(t, 1)
	// What a crash leaves behind: a row that was claimed but never finished.
	_, err := pool.Exec(context.Background(),
		`UPDATE webhook_outbox SET attempts = 1, next_try_at = now() + interval '300 milliseconds'`)
	if err != nil {
		t.Fatal(err)
	}
	r := newReceiver(t, func(int) int { return 200 })
	stop := run(sender(pool, r.URL))
	eventually(t, "delivered", func() bool { return count(t, pool, `delivered_at IS NOT NULL AND attempts = 2`) == 1 })
	stop()
}
