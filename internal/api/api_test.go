package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abhinav343/wallet-ledger/internal/api"
	"github.com/abhinav343/wallet-ledger/internal/ledger"
	"github.com/abhinav343/wallet-ledger/internal/testdb"
)

type client struct {
	t   *testing.T
	url string
}

// start runs the service with wallets 2 and 3 (1 is the system wallet); 2 holds 10,000 paise.
func start(t *testing.T) client {
	t.Helper()
	l, err := ledger.New(context.Background(), testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.New(l))
	t.Cleanup(server.Close)
	c := client{t, server.URL}
	c.want(201, "POST", "/wallets", "", `{"name":"Asha"}`)
	c.want(201, "POST", "/wallets", "", `{"name":"Ravi"}`)
	c.want(201, "POST", "/wallets/2/deposits", "setup", `{"amount_paise":10000}`)
	return c
}

func (c client) want(status int, method, path, key, body string) (string, http.Header) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != status {
		c.t.Errorf("%s %s %.80s: got %d %s, want %d", method, path, body, resp.StatusCode, got, status)
	}
	return string(got), resp.Header
}

func (c client) wantBalance(id, paise int) {
	c.t.Helper()
	got, _ := c.want(200, "GET", fmt.Sprint("/wallets/", id), "", "")
	if !strings.Contains(got, fmt.Sprintf(`"balance_paise":%d,`, paise)) {
		c.t.Errorf("want %d paise, got %s", paise, got)
	}
}

func TestBadBodiesMoveNothing(t *testing.T) {
	c := start(t)
	for i, body := range []string{
		`{"from":2,"to":3,"amount_paise":0}`,
		`{"from":2,"to":3,"amount_paise":-1}`,
		`{"from":2,"to":3,"amount_paise":1.5}`,
		`{"from":2,"to":3,"amount_paise":"100"}`,
		`{"from":2,"to":3,"amount_paise":null}`,
		`{"from":2,"to":3}`,
		`{"from":2,"to":3,"amount_paise":9223372036854775808}`,
		`{"from":2,"to":3,"amount_paise":100,"fee":1}`,
		`{"from":2,"to":3,"amount_paise":100}{"again":1}`,
		`{"from":2,"to":3,"amount_paise":100`,
		`[]`, `null`, ``,
		`{"from":2,"to":3,"amount_paise":100,"x":"` + strings.Repeat("x", 20_000) + `"}`,
	} {
		c.want(400, "POST", "/transfers", fmt.Sprint("bad", i), body)
	}
	c.wantBalance(2, 10_000)
	c.wantBalance(3, 0)
}

func TestStatusCodes(t *testing.T) {
	c := start(t)
	ok := `{"from":2,"to":3,"amount_paise":100}`
	c.want(400, "POST", "/transfers", "", ok)
	c.want(400, "POST", "/transfers", strings.Repeat("k", 201), ok)
	c.want(400, "POST", "/transfers", "same", `{"from":2,"to":2,"amount_paise":100}`)
	c.want(404, "POST", "/transfers", "nobody", `{"from":2,"to":99,"amount_paise":100}`)
	c.want(422, "POST", "/transfers", "poor", `{"from":3,"to":2,"amount_paise":100}`)
	c.want(400, "POST", "/wallets", "", `{"name":"  "}`)
	c.want(400, "POST", "/wallets", "", `{"name":"a\u0000b"}`)
	c.want(400, "POST", "/wallets", "", `{"name":"`+strings.Repeat("é", 101)+`"}`)
	c.want(201, "POST", "/wallets", "", `{"name":"`+strings.Repeat("é", 100)+`"}`)
	c.want(404, "GET", "/wallets/99", "", "")
	c.want(404, "GET", "/wallets/abc", "", "")
	c.want(404, "GET", "/wallets/1", "", "") // the system wallet is internal
	c.want(404, "GET", "/wallets/99/entries", "", "")
	c.want(404, "POST", "/wallets/99/deposits", "d", `{"amount_paise":1}`)
	c.want(400, "GET", "/wallets/2/entries?limit=0", "", "")
	c.want(400, "GET", "/wallets/2/entries?before=x", "", "")
	c.want(405, "DELETE", "/wallets/2", "", "")
	c.want(200, "GET", "/health", "", "")
	c.want(200, "GET", "/", "", "")
}

func TestRepeatIsTheSameByteForByte(t *testing.T) {
	c := start(t)
	first, header := c.want(201, "POST", "/transfers", "k", `{"from":2,"to":3,"amount_paise":100}`)
	if header.Get("Idempotent-Replayed") != "" {
		t.Error("first answer is marked as a repeat")
	}
	// Same request written differently.
	again, header := c.want(201, "POST", "/transfers", "k", `{ "amount_paise": 100, "to": 3, "from": 2 }`)
	if again != first || header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("first %s again %s header %v", first, again, header)
	}
	c.want(409, "POST", "/transfers", "k", `{"from":2,"to":3,"amount_paise":101}`)
	c.wantBalance(3, 100)
}

func TestNewWalletHasEmptyHistoryNotNull(t *testing.T) {
	c := start(t)
	if got, _ := c.want(200, "GET", "/wallets/3/entries", "", ""); strings.TrimSpace(got) != `{"entries":[]}` {
		t.Errorf("got %s", got)
	}
}
