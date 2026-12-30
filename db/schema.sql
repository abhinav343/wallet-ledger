-- Applied every time the service starts, so each statement must be safe to repeat.
SELECT pg_advisory_xact_lock(7301);  -- two services starting together take turns

CREATE TABLE IF NOT EXISTS wallets (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name          TEXT        NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 100),
    is_system     BOOLEAN     NOT NULL DEFAULT FALSE,   -- the source of deposits; the only wallet allowed below zero
    balance_paise BIGINT      NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (is_system OR balance_paise >= 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS one_system_wallet ON wallets (is_system) WHERE is_system;
INSERT INTO wallets (name, is_system)
SELECT 'System', TRUE WHERE NOT EXISTS (SELECT 1 FROM wallets WHERE is_system);

CREATE TABLE IF NOT EXISTS transfers (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    from_wallet  BIGINT      NOT NULL REFERENCES wallets (id),
    to_wallet    BIGINT      NOT NULL REFERENCES wallets (id),
    amount_paise BIGINT      NOT NULL CHECK (amount_paise > 0),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (from_wallet <> to_wallet)
);

-- Two rows per transfer: minus for the sender, plus for the receiver.
CREATE TABLE IF NOT EXISTS entries (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    transfer_id  BIGINT NOT NULL REFERENCES transfers (id),
    wallet_id    BIGINT NOT NULL REFERENCES wallets (id),
    amount_paise BIGINT NOT NULL CHECK (amount_paise <> 0),
    UNIQUE (transfer_id, wallet_id)
);
CREATE INDEX IF NOT EXISTS entries_by_wallet ON entries (wallet_id, id DESC);

-- What happened to each request, so a repeat gets the first answer.
CREATE TABLE IF NOT EXISTS idempotency_keys (
    key          TEXT PRIMARY KEY,
    request_hash TEXT        NOT NULL,                    -- tells a true repeat from a reused key
    transfer_id  BIGINT      REFERENCES transfers (id),   -- set if the money moved
    refusal      TEXT,                                    -- set if it was refused
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (transfer_id IS NULL OR refusal IS NULL)
);

CREATE TABLE IF NOT EXISTS webhook_outbox (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    transfer_id  BIGINT      NOT NULL REFERENCES transfers (id),
    attempts     INT         NOT NULL DEFAULT 0,
    next_try_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at TIMESTAMPTZ,
    last_error   TEXT
);
CREATE INDEX IF NOT EXISTS webhooks_waiting ON webhook_outbox (next_try_at) WHERE delivered_at IS NULL;
