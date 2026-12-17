# RDBMS source (`type: rdbms`)

Reads rows from a PostgreSQL or SQLite table (or view) in batches, using
**keyset** pagination (incremental, recommended) or **offset** pagination.

- [Options reference](#options-reference)
- [Keyset mode (incremental)](#keyset-mode-incremental)
  - [Date-only or low-precision change columns](#date-only-or-low-precision-change-columns)
- [Soft deletes: syncing current state](#soft-deletes)
- [Offset mode](#offset-mode)
- [Joins and custom SQL: use a view](#joins-and-custom-sql-use-a-view)
- [Protecting the source database](#protecting-the-source-database)
- [Limitations](#limitations)

## Options reference

| Option | Type | Default | Description |
|---|---|---|---|
| `connection` | string | **required** | Name of an entry under top-level `connections:` (pool limits live there). |
| `table` | identifier | **required** | `table` or `schema.table`; a view works too. |
| `columns` | list | `*` | Columns to read. Key columns are added automatically if missing. |
| `where` | SQL | — | Static predicate ANDed into every query, e.g. `tenant_id = 7`. It is trusted operator config; `;` is rejected. |
| `mode` | `keyset` \| `offset` | `keyset` | Pagination strategy. |
| `key_columns` | list | **required** | Ordered unique key, e.g. `[id]` or `[updated_at, id]`. |
| `batch_size` | int | pipeline `batch.size` | Rows per query (1–100000). |
| `query_timeout` | duration | `60s` | Per-query timeout. Timed-out queries are retried. |
| `rate_limit.qps` / `.burst` | float / int | unlimited | Max queries per second against the source. |
| `cursor_scope` | `pipeline` \| `run` | keyset: `pipeline`; offset: `run` | Whether the saved position carries over to the next run. |

## Keyset mode (incremental)

Each query continues strictly after the last key loaded:

```sql
SELECT <columns> FROM <table>
WHERE (<where>) AND (updated_at, id) > ($last_updated_at, $last_id)
ORDER BY updated_at, id
LIMIT <batch_size>
```

The last `(updated_at, id)` of every loaded batch is checkpointed. With the
default `cursor_scope: pipeline`, the next run continues from there, so each run
reads **only rows inserted or changed since the previous one**.

Requirements:
- **`key_columns` must be unique together and `NOT NULL`.** A `NULL` key fails the run with a clear error.
  Otherwise the cursor would match nothing and the pipeline would silently stall. Backfill the
  NULLs, or exclude them with `where: "updated_at IS NOT NULL"`.
- **Index the key**: `CREATE INDEX ON orders (updated_at, id)`. Without it every batch is a sort over the table.
- **`[id]` alone** captures inserts only (for append-only tables).
  **`[updated_at, id]`** captures inserts and updates, provided `updated_at` changes on every write.

### Date-only or low-precision change columns

Keyset sync assumes a row's key **moves forward** every time it changes. A
`DATE` column (or a timestamp truncated to whole seconds or minutes) breaks
that assumption: every write within the same day keeps the same value, so the
row's key doesn't move.

1. A run at 10:00 loads `(2026-12-17, 1)` … `(2026-12-17, 500)` and checkpoints `(2026-12-17, 500)`.
2. At 14:00 row 42 is updated or soft-deleted. Its key is still `(2026-12-17, 42)`.
3. `(2026-12-17, 42) > (2026-12-17, 500)` is false, so the change is **never synced**,
   unless the row happens to be touched again on a later day.

New rows with an `id` below the checkpoint are lost in the same way. Nothing
fails and nothing is logged.

The rule: **only read a change-column value once it can no longer be assigned
to new writes.** With a lag (`where`) of at least the column's granularity plus
your longest write transaction, every value the cursor passes is final. The
`2 minutes` lag in the [soft-delete pattern](#2-add-a-lag-for-late-committing-transactions)
already covers second-precision timestamps. For a `DATE` column, pick one of
these, best first.

**1. Use a real timestamp (recommended).** Convert the column to `timestamptz`.
If you can't change the application's column, add a separate one maintained
by a trigger and key on it:

```sql
ALTER TABLE public.orders ADD COLUMN etl_updated_at timestamptz NOT NULL DEFAULT clock_timestamp();

CREATE OR REPLACE FUNCTION touch_etl_updated_at() RETURNS trigger AS $$
BEGIN
  NEW.etl_updated_at := clock_timestamp();
  RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER orders_touch_etl_updated_at
  BEFORE INSERT OR UPDATE ON public.orders
  FOR EACH ROW EXECUTE FUNCTION touch_etl_updated_at();

CREATE INDEX ON public.orders (etl_updated_at, id);
```

```yaml
key_columns: [etl_updated_at, id]
where: "etl_updated_at < now() - interval '2 minutes'"
```

**2. Sync only finished days.** Once a day is over, no write can get that date
any more, so the cursor never passes a value that will be reused:

```yaml
schedule: { cron: "15 0 * * *", timezone: UTC }   # daily, just after midnight
source:
  key_columns: [updated_at, id]
  where: "updated_at < (now() - interval '15 minutes')::date"
```

The 15-minute lag covers a transaction that set the date just before midnight
but committed after it. The destination is up to a day behind. This assumes the
application assigns dates in the same timezone as the database's `now()`; if
not, widen the lag by the offset.

**3. Re-read recent days on every run.** For intraday freshness without a schema
change, drop the cross-run cursor and rescan a window that covers every date
still receiving writes:

```yaml
source:
  key_columns: [id]
  cursor_scope: run                          # start from scratch every run
  where: "updated_at >= current_date - 1"    # today and yesterday
destination:
  conflict_keys: [order_id]
  version_column: source_updated_at
```

Reloading rows is safe: upserts are idempotent, and `version_column` lets
newer-**or-equal** versions win, so a second update on the same day still
overwrites the first. The cost is reading the whole window on every run. That's
fine for small daily volumes, but expensive for large tables or frequent
schedules.

## Soft deletes

Use this pattern to keep a destination equal to the **current state** of a
source that soft-deletes rows (sets `deleted_at` instead of `DELETE`).

### 1. Every write must bump `updated_at`, including the soft delete

The sync only sees rows whose `(updated_at, id)` moves past the checkpoint. If
the application sets `deleted_at` without touching `updated_at`, the delete is
never synced. Enforce it in the database:

```sql
CREATE OR REPLACE FUNCTION touch_updated_at() RETURNS trigger AS $$
BEGIN
  NEW.updated_at := clock_timestamp();  -- actual write time, not transaction start like now()
  RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER orders_touch_updated_at
  BEFORE INSERT OR UPDATE ON public.orders
  FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE INDEX IF NOT EXISTS orders_keyset_idx ON public.orders (updated_at, id);
```

### 2. Add a lag for late-committing transactions

A row's `updated_at` is assigned *before* its transaction commits. If a run
reads past that timestamp while the transaction is still open, the row is
committed "behind" the cursor and **skipped forever**. Only read rows older than
your longest write transaction:

```yaml
where: "updated_at < now() - interval '2 minutes'"
```

The trade-off is that the destination always lags the source by at least this interval.

### 3. Load the delete flag; never filter on fields that can change

Do **not** drop `deleted_at IS NOT NULL` rows with a `filter` transform. The row
was loaded while it was live; when it is later soft-deleted, the filter drops
the change and the destination keeps the **live copy forever**. The same applies
to any field that can change (`status`, `active`, …): a row that stops matching
the filter is never updated again.

Copy the flag to the destination and filter where the data is read:

```sql
CREATE VIEW analytics.orders_current AS
  SELECT * FROM analytics.orders WHERE deleted_at IS NULL;
```

Filtering in the pipeline is safe only on fields that never change after insert (e.g. `tenant_id`, `country_of_registration`).

### 4. Make upserts monotonic

Set `version_column` to the copied `updated_at`, so a replayed or out-of-order
batch never overwrites a newer row with an older one.

### Complete pipeline

```yaml
- id: orders-sync
  schedule: { interval: 1m }
  source:
    type: rdbms
    connection: app_db
    table: public.orders
    columns: [id, customer_email, status, amount, updated_at, deleted_at]
    key_columns: [updated_at, id]
    where: "updated_at < now() - interval '2 minutes'"
    rate_limit: { qps: 5 }
  transforms:
    - type: rename
      mapping: { customer_email: email }
  destination:
    type: rdbms
    connection: warehouse
    table: analytics.orders
    columns:
      order_id: id
      email: email
      status: status
      amount: amount
      source_updated_at: updated_at
      deleted_at: deleted_at
    conflict_keys: [order_id]
    version_column: source_updated_at
```

With all four rules in place, the destination converges to the source's current
state, soft-deleted rows included, across crashes, retries and replica changes.

**Not covered:** hard `DELETE`s (e.g. a retention job or an admin script) are
invisible to polling. Make them soft deletes, or periodically reconcile.
Intermediate states between two runs are also not captured (A→B→C syncs as C),
which is fine for current-state replication but not for audit history. For
either of those you need log-based CDC (see [limitations](../LIMITATIONS.md#incremental-extraction-and-cdc)).

## Offset mode

```sql
SELECT ... ORDER BY <key_columns> LIMIT <batch_size> OFFSET <n>
```

The saved position is the offset, and by default it only applies within one run
(`cursor_scope: run`). Each run re-reads the whole table, and a crashed run
resumes at its offset. Use it for small tables or full refreshes. Large offsets
get progressively slower, and rows inserted or deleted mid-run shift later pages.

## Joins and custom SQL: use a view

The source reads a single table or view by name. Free-form SQL isn't accepted, which
rules out SQL injection through config and keeps queries predictable. For joins,
computed columns or JSON extraction, create a view and point `table` at it:

```sql
CREATE VIEW etl.orders_enriched AS
SELECT o.id, o.updated_at, o.deleted_at, o.amount, c.country
FROM orders o JOIN customers c ON c.id = o.customer_id;
```

Keyset over a view needs `updated_at` to reflect changes to **every** joined
table. Otherwise a change only in `customers` is not picked up. The usual
approach is `GREATEST(o.updated_at, c.updated_at) AS updated_at`, which is no
longer indexable. Prefer syncing the tables separately and joining in the warehouse.

## Protecting the source database

- **Read-only connection**: set `read_only: true` on the source's connection (or tick "Read-only"
  in the console). Destinations then refuse it, and every session is opened read-only
  (PostgreSQL `default_transaction_read_only=on`, SQLite `query_only`), so the database rejects
  writes even if something tried. Pair it with a database role that has only `SELECT` grants.

- **Pool size**: `connections.<name>.max_open_conns` caps connections from each pod. A pipeline uses one connection at a time for reads.
- **Query rate**: `rate_limit.qps` caps queries per second. Only one replica runs a pipeline at a time, so this is a cluster-wide limit.
- **Batch size and timeout**: keep `batch_size × row size` modest, and set `query_timeout` below any server-side `statement_timeout`.
- **Read replica**: point the connection at a replica when possible. Note that replica lag adds to the late-commit window (rule 2), so increase the lag accordingly.

## Limitations

- Dialects: PostgreSQL and SQLite only (adding MySQL means implementing `sqldb.Dialect`).
- One table or view per source; no free-form SQL.
- Keyset requires a unique, NOT NULL, indexable ordered key.
- Hard deletes and intermediate states are not captured (see above).
- SQLite: timestamp keys are compared as stored text. Use integer keys or a consistent ISO-8601 format.
- See also the [engine-wide limitations](../LIMITATIONS.md).
