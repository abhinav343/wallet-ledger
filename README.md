# Wallet Ledger

A small payment service in Go and PostgreSQL: wallets, transfers and webhooks. It is a learning project with test money. It has
no login, so don't put it on the open internet.

## Rules it keeps

1. Money is stored as whole paise, never as a decimal.
2. Every transfer writes two entries that add up to zero.
3. A request repeated with the same `Idempotency-Key` gets the first answer and moves no money.
4. The same key with a different request is refused.
5. A wallet can't go below zero, however many transfers arrive together.

## Run it

```
docker compose up --build
```

Then open http://127.0.0.1:8080. Without Docker, set `DATABASE_URL` to an empty PostgreSQL 17 database and run `go run .`

| Setting | Meaning | Default |
|---|---|---|
| `DATABASE_URL` | PostgreSQL address | needed |
| `ADDR` | Where to listen | `127.0.0.1:8080` |
| `WEBHOOK_URL` | Where to send an event after each transfer | off |
| `WEBHOOK_SECRET` | Signs each event; needed with `WEBHOOK_URL` | |

## API

| Request | Does | Success | Refusals |
|---|---|---|---|
| `POST /wallets` | Creates a wallet | 201 | 400 |
| `GET /wallets/{id}` | Balance | 200 | 404 |
| `GET /wallets/{id}/entries` | History, newest first; `limit` and `before` give pages | 200 | 400, 404 |
| `POST /wallets/{id}/deposits` | Adds test money from the system wallet | 201 | 400, 404, 409, 422 |
| `POST /transfers` | Moves money | 201 | 400, 404, 409, 422 |

`POST /transfers` takes `{"from": 2, "to": 3, "amount_paise": 5000}`. Transfers and deposits need an `Idempotency-Key` header.
409 means the key was used for a different request. 422 means there isn't enough money, or the balance would be too large to store.

## How a transfer works

One database transaction ([move.go](internal/ledger/move.go)):

1. Save the key. If another request is using the same key, this waits for it and then returns its answer.
2. Lock both wallets in id order, so two opposite transfers can't block each other forever.
3. Check the balance, write the transfer and its two entries, update both balances, add a webhook to the outbox.
4. Save the result with the key and commit. A refusal is saved too: to try again after a refusal, use a new key.

Webhooks are sent afterwards ([webhook.go](internal/webhook/webhook.go)). One goroutine reads the outbox and passes events over a
channel to four workers. A failed send is retried up to 10 times, waiting longer each time. On shutdown the service finishes the
sends it has started. An event can arrive twice after a crash, so receivers should skip an `event_id` they have seen. The
`X-Signature` header is the HMAC-SHA256 of the body.

## Tests

| What | Tool | Size |
|---|---|---|
| Money rules, parallel requests, API, webhooks | Go, with the race detector | 23 tests |
| API from outside | Postman | 26 requests, 49 checks |
| Web page | Selenium | 11 tests |

After every ledger test, the whole database is checked: each transfer adds to zero, and each balance equals the sum of its entries.
The cases are listed in [docs/test-plan.md](docs/test-plan.md).

```
TEST_DATABASE_URL=postgres://user:password@localhost:5432/empty_db go test -race ./...
npx newman run postman/wallet-ledger.postman_collection.json      # with the service running
pip install -r e2e/requirements.txt && pytest e2e                 # with the service running
```

## Speed

About 3,200 to 3,800 transfers a second in three runs of `go test -run xxx -bench Transfer -cpu 32 ./internal/ledger`. That is on a laptop
(Intel i7-1165G7) with the database on the same machine, 32 parallel callers and separate wallets for each. It calls the ledger
directly, so HTTP is not included. Transfers from one wallet are slower, because they wait for each other.

## Limits

- No login, currencies or limits per user.
- Keys are kept forever. A real service would delete old ones.
- Every deposit locks the system wallet, so deposits run one at a time.
- An event that fails 10 times stays in the outbox with its last error, and nobody is told.
