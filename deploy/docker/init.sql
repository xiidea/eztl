-- Demo schemas for docker-compose.
CREATE SCHEMA IF NOT EXISTS app;
CREATE SCHEMA IF NOT EXISTS analytics;

CREATE TABLE IF NOT EXISTS app.orders (
  id           BIGSERIAL PRIMARY KEY,
  email        TEXT        NOT NULL,
  status       TEXT        NOT NULL,
  amount_cents BIGINT      NOT NULL,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS orders_keyset_idx ON app.orders (updated_at, id);

INSERT INTO app.orders (email, status, amount_cents, updated_at)
SELECT 'user' || g || '@example.com',
       (ARRAY['draft','paid','shipped','refunded'])[1 + g % 4],
       (g * 137) % 100000,
       now() - (interval '1 second' * (20000 - g))
FROM generate_series(1, 20000) AS g;

CREATE TABLE IF NOT EXISTS analytics.orders (
  order_id          BIGINT PRIMARY KEY,
  email_hash        TEXT,
  status            TEXT,
  amount_cents      DOUBLE PRECISION,
  source_updated_at TIMESTAMPTZ,
  etl_run_key       TEXT
);
