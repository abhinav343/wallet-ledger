// Package api turns HTTP requests into ledger calls.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/abhinav343/wallet-ledger/internal/ledger"
	"github.com/abhinav343/wallet-ledger/web"
)

const maxBody = 16 << 10 // the largest valid request is far smaller

type server struct{ ledger *ledger.Ledger }

func New(l *ledger.Ledger) http.Handler {
	s := server{l}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", web.Page)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("POST /wallets", s.createWallet)
	mux.HandleFunc("GET /wallets/{id}", s.wallet)
	mux.HandleFunc("GET /wallets/{id}/entries", s.entries)
	mux.HandleFunc("POST /wallets/{id}/deposits", s.deposit)
	mux.HandleFunc("POST /transfers", s.transfer)
	return mux
}

func (s server) health(w http.ResponseWriter, r *http.Request) {
	reply(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s server) createWallet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !read(w, r, &body) {
		return
	}
	wallet, err := s.ledger.CreateWallet(r.Context(), body.Name)
	finish(w, r, http.StatusCreated, wallet, err)
}

func (s server) wallet(w http.ResponseWriter, r *http.Request) {
	wallet, err := s.ledger.Wallet(r.Context(), walletID(r))
	finish(w, r, http.StatusOK, wallet, err)
}

func (s server) entries(w http.ResponseWriter, r *http.Request) {
	limit, before := 50, int64(0)
	if v := r.FormValue("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			refuse(w, http.StatusBadRequest, "limit must be 1 to 100")
			return
		}
		limit = n
	}
	if v := r.FormValue("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			refuse(w, http.StatusBadRequest, "before must be an entry id")
			return
		}
		before = n
	}
	entries, err := s.ledger.Entries(r.Context(), walletID(r), before, limit)
	finish(w, r, http.StatusOK, map[string]any{"entries": entries}, err)
}

func (s server) deposit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AmountPaise int64 `json:"amount_paise"`
	}
	if !read(w, r, &body) {
		return
	}
	t, repeated, err := s.ledger.Deposit(r.Context(), r.Header.Get("Idempotency-Key"), walletID(r), body.AmountPaise)
	markRepeat(w, repeated)
	finish(w, r, http.StatusCreated, t, err)
}

func (s server) transfer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From        int64 `json:"from"`
		To          int64 `json:"to"`
		AmountPaise int64 `json:"amount_paise"`
	}
	if !read(w, r, &body) {
		return
	}
	t, repeated, err := s.ledger.Transfer(r.Context(), r.Header.Get("Idempotency-Key"), body.From, body.To, body.AmountPaise)
	markRepeat(w, repeated)
	finish(w, r, http.StatusCreated, t, err)
}

// walletID reads the id from the path. Anything that isn't a number becomes 0,
// which no wallet has, so it is answered with 404 like any other unknown wallet.
func walletID(r *http.Request) int64 {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// read decodes the JSON body strictly: no unknown fields, no decimals or text
// where a whole number belongs, and nothing after the object.
func read(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(into)
	if err == nil {
		if _, extra := dec.Token(); extra == io.EOF {
			return true
		}
	}
	refuse(w, http.StatusBadRequest, "body must be one JSON object with the documented fields")
	return false
}

func markRepeat(w http.ResponseWriter, repeated bool) {
	if repeated {
		w.Header().Set("Idempotent-Replayed", "true")
	}
}

var statusOf = map[ledger.Refusal]int{
	ledger.BadName:        http.StatusBadRequest,
	ledger.BadAmount:      http.StatusBadRequest,
	ledger.BadKey:         http.StatusBadRequest,
	ledger.SameWallet:     http.StatusBadRequest,
	ledger.WalletNotFound: http.StatusNotFound,
	ledger.KeyReused:      http.StatusConflict,
	ledger.NotEnoughMoney: http.StatusUnprocessableEntity,
	ledger.BalanceTooBig:  http.StatusUnprocessableEntity,
}

// finish sends the result, or the right error. Details of an unexpected error go
// to the log and not to the caller.
func finish(w http.ResponseWriter, r *http.Request, status int, result any, err error) {
	var refusal ledger.Refusal
	switch {
	case err == nil:
		reply(w, status, result)
	case errors.As(err, &refusal) && statusOf[refusal] != 0:
		refuse(w, statusOf[refusal], refusal.Error())
	default:
		slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		refuse(w, http.StatusInternalServerError, "something went wrong, try again with the same Idempotency-Key")
	}
}

func refuse(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"error": message})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
