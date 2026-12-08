-- Rule set versions are immutable once created. The body is stored as TEXT
-- (not JSONB) so the bytes, and therefore the checksum, never change.
CREATE TABLE IF NOT EXISTS rule_sets (
    version            BIGSERIAL PRIMARY KEY,
    body               TEXT        NOT NULL,
    checksum           TEXT        NOT NULL,
    description        TEXT        NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    first_published_at TIMESTAMPTZ
);

-- Exactly one row: the version every replica should price with. epoch goes
-- up by one on every publish (also when an older version is re-published as
-- a rollback), so replicas can tell "changed" without comparing versions.
CREATE TABLE IF NOT EXISTS active_rule_set (
    singleton    BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    version      BIGINT REFERENCES rule_sets(version),
    epoch        BIGINT NOT NULL DEFAULT 0,
    published_at TIMESTAMPTZ
);
INSERT INTO active_rule_set (singleton) VALUES (TRUE) ON CONFLICT DO NOTHING;

-- Audit: which version was live from when.
CREATE TABLE IF NOT EXISTS publish_log (
    epoch        BIGINT PRIMARY KEY,
    version      BIGINT NOT NULL REFERENCES rule_sets(version),
    published_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Replica heartbeats: which rule set each replica has loaded.
CREATE TABLE IF NOT EXISTS replicas (
    id             TEXT PRIMARY KEY,
    loaded_version BIGINT,
    loaded_epoch   BIGINT NOT NULL DEFAULT 0,
    heartbeat_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Every quote with everything needed to reprice it identically later.
CREATE TABLE IF NOT EXISTS quotes (
    id               UUID PRIMARY KEY,
    rule_set_version BIGINT      NOT NULL REFERENCES rule_sets(version),
    customer_id      TEXT,
    branch_id        TEXT,
    priced_at        TIMESTAMPTZ NOT NULL,
    lines            JSONB       NOT NULL,
    context          JSONB       NOT NULL,
    result           JSONB       NOT NULL,
    total            BIGINT      NOT NULL,
    trace_hash       TEXT        NOT NULL,
    replica          TEXT        NOT NULL
);

-- One row per customer: the per-customer lock that serialises redemptions
-- across replicas (SELECT ... FOR UPDATE), without any global lock.
CREATE TABLE IF NOT EXISTS customers (
    id         TEXT PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS orders (
    id               UUID PRIMARY KEY,
    idempotency_key  TEXT        NOT NULL UNIQUE,
    request_hash     TEXT        NOT NULL,
    quote_id         UUID        NOT NULL REFERENCES quotes(id),
    customer_id      TEXT,
    branch_id        TEXT,
    rule_set_version BIGINT      NOT NULL REFERENCES rule_sets(version),
    status           TEXT        NOT NULL CHECK (status IN ('PENDING','CONFIRMED','CANCELLED','EXPIRED')),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    confirmed_at     TIMESTAMPTZ,
    lines            JSONB       NOT NULL,
    context          JSONB       NOT NULL,
    result           JSONB       NOT NULL,
    total            BIGINT      NOT NULL,
    quote_total      BIGINT      NOT NULL,
    response_status  INT         NOT NULL,
    response         JSONB       NOT NULL
);
CREATE INDEX IF NOT EXISTS orders_customer_created ON orders (customer_id, created_at);
CREATE INDEX IF NOT EXISTS orders_created ON orders (created_at);
CREATE INDEX IF NOT EXISTS orders_pending ON orders (expires_at) WHERE status = 'PENDING';

-- A claim of a once-per-N-days offer. It counts while its order is
-- CONFIRMED, or PENDING and not yet expired. An abandoned order therefore
-- frees its claim automatically when the hold expires; no job is needed
-- for correctness.
CREATE TABLE IF NOT EXISTS customer_claims (
    order_id    UUID        NOT NULL REFERENCES orders(id),
    rule_id     TEXT        NOT NULL,
    customer_id TEXT        NOT NULL,
    window_days INT         NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (order_id, rule_id)
);
CREATE INDEX IF NOT EXISTS claims_customer ON customer_claims (customer_id, rule_id, created_at);

CREATE TABLE IF NOT EXISTS order_returns (
    order_id   UUID        NOT NULL REFERENCES orders(id),
    line_id    TEXT        NOT NULL,
    refund     BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (order_id, line_id)
);
