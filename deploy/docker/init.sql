-- Demo schemas for docker-compose: an OLTP-style source with soft deletes and
-- a warehouse table kept in sync by eztl.
CREATE SCHEMA IF NOT EXISTS app;
CREATE SCHEMA IF NOT EXISTS analytics;

CREATE TABLE IF NOT EXISTS app.orders (
  id           BIGSERIAL PRIMARY KEY,
  email        TEXT        NOT NULL,
  status       TEXT        NOT NULL,
  amount_cents BIGINT      NOT NULL,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),  -- keyset key: must be NOT NULL
  deleted_at   TIMESTAMPTZ                                       -- soft delete marker
);
CREATE INDEX IF NOT EXISTS orders_keyset_idx ON app.orders (updated_at, id);

INSERT INTO app.orders (email, status, amount_cents, updated_at)
SELECT 'user' || g || '@example.com',
       (ARRAY['draft','paid','shipped','refunded'])[1 + g % 4],
       (g * 137) % 100000,
       now() - (interval '1 second' * (20000 - g)) - interval '1 hour'
FROM generate_series(1, 20000) AS g;

-- Every write (including a soft delete) bumps updated_at, so the incremental
-- sync sees it. clock_timestamp() is the actual write time, not the
-- transaction start time like now().
CREATE OR REPLACE FUNCTION app.touch_updated_at() RETURNS trigger AS $$
BEGIN
  NEW.updated_at := clock_timestamp();
  RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER orders_touch_updated_at
  BEFORE INSERT OR UPDATE ON app.orders
  FOR EACH ROW EXECUTE FUNCTION app.touch_updated_at();

CREATE TABLE IF NOT EXISTS analytics.orders (
  order_id          BIGINT PRIMARY KEY,
  email_hash        TEXT,
  status            TEXT,
  amount_cents      DOUBLE PRECISION,
  source_updated_at TIMESTAMPTZ,
  deleted_at        TIMESTAMPTZ,
  etl_run_key       TEXT
);

-- Consumers read live rows through a view; filtering happens here, not in the
-- pipeline, so status changes and soft deletes are never lost.
CREATE OR REPLACE VIEW analytics.orders_current AS
  SELECT * FROM analytics.orders
  WHERE deleted_at IS NULL AND status IN ('paid', 'shipped', 'refunded');
