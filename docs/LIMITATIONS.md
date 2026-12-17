# Known limitations (v0.1)

This page lists what Easy ETL does **not** do today, or does with caveats, so you
can decide whether it fits a workload before you depend on it. Each item says
what happens, why, and the workaround if there is one. Source-specific details are in
[sources/rdbms.md](sources/rdbms.md) and [sources/rest.md](sources/rest.md).

- [Delivery guarantees](#delivery-guarantees)
- [Incremental extraction and CDC](#incremental-extraction-and-cdc)
- [Scheduling](#scheduling)
- [Scaling and throughput](#scaling-and-throughput)
- [Sources](#sources)
- [Transforms](#transforms)
- [Destinations](#destinations)
- [State store and availability](#state-store-and-availability)
- [Configuration and operations](#configuration-and-operations)
- [Observability](#observability)
- [Security](#security)
- [Platform support](#platform-support)
- [Operational recipes](#operational-recipes)

## Delivery guarantees

| What | Detail |
|---|---|
| **At-least-once between checkpoints** | A crash after a batch is written but before its checkpoint is saved replays that batch. It is *effectively once* only when the destination write is idempotent: `mode: upsert` or `insert_ignore` with `conflict_keys`. |
| **`mode: insert` is not replay-safe** | A replayed batch fails with a duplicate-key error (with a primary key) or inserts duplicates (without one). Use `upsert`/`insert_ignore` unless the table tolerates duplicates. |
| **Destination writes are not token-fenced** | Checkpoints and run status are rejected for a stale lease holder, but destination writes are guarded only by a local lease check before each batch. A pod that freezes (GC pause, network partition) right after that check can still write **one** batch after losing the lease. Upserts make this harmless, and `version_column` stops it from overwriting newer data. With `insert` it can duplicate. |
| **Ordering only with `load_workers: 1`** | With more loaders, batches commit out of order. This is safe with unique keys per run or `version_column`; otherwise an older version of a row can win. |
| **No cross-pipeline transactions** | Each pipeline is independent; there is no atomic "load A and B together". |

## Incremental extraction and CDC

Easy ETL uses **query-based** incremental extraction (keyset polling on
`(updated_at, id)`), not log-based CDC.

| Not captured | Why | Workaround |
|---|---|---|
| **Hard deletes** | A deleted row never appears in a `SELECT` | Soft deletes ([pattern](sources/rdbms.md#soft-deletes)) or periodic reconciliation |
| **Intermediate states** | Polling sees the latest version only (A→B→C syncs as C) | Fine for current-state sync; use log-based CDC for history/audit |
| **Rows committed late** | `updated_at` is set before commit; a run can pass it first | `where: "updated_at < now() - interval '…'"` lag |
| **Updates without an `updated_at` bump** | The cursor only moves on key change | Trigger that sets `updated_at` on every write |
| **Same-day changes when `updated_at` is a `DATE`** (or truncated to seconds/minutes) | Writes after the cursor passes a value reuse it, so the row's key doesn't move | Real timestamp column, sync only finished days, or rescan a recent window ([details](sources/rdbms.md#date-only-or-low-precision-change-columns)) |
| **REST: anything incremental** | REST positions only apply within one run; parameters can't reference the last checkpoint | Every run is a full pass; upserts keep it idempotent |

Log-based CDC (PostgreSQL logical replication) isn't implemented. It would fit
the existing design: the WAL position (LSN) becomes the cursor, each run reads
WAL up to the position recorded at its start, and the pipeline lease already
guarantees one reader per replication slot. It needs a source-acknowledgement
hook and delete support in the destination.

## Scheduling

| What | Detail |
|---|---|
| **Missed slots are coalesced, not back-filled** | Only the latest slot within `misfire_grace` runs. If the cluster was down for 3 hourly slots, one run happens. With incremental sources that run catches up on all the data anyway. |
| **Overlapping runs are skipped** | If a run lasts longer than the schedule interval, slots that come due meanwhile are skipped (the lease is busy). The next slot runs after it finishes, if within `misfire_grace`. |
| **Start latency** | Runs start up to `tick_interval + tick_jitter` (default 5s + 1s) after the slot time. |
| **No backfill** | "Run now" (console or `POST /pipelines/{id}/runs`) runs a pipeline immediately under the normal lease protocol, but there is no "re-run the 10:00 slot" action. Two requests within the same second coalesce into one run. To re-run a past slot, see [recipes](#operational-recipes). |
| **No dependencies between pipelines (DAG)** | Pipelines are independent; there is no "run B after A succeeds". |
| **Minimum interval 1s; cron at second precision** | — |

## Scaling and throughput

| What | Detail |
|---|---|
| **A pipeline runs on one pod at a time** | This is how double execution is prevented. Adding replicas raises **total** capacity across pipelines, but a single large pipeline doesn't get faster from more pods. Per-pipeline throughput comes from `batch.size`, `transform_workers`, `load_workers` and the source/destination limits. |
| **No partitioned/sharded pipelines** | One table can't be split across pods automatically. Workaround: define several pipelines with disjoint `where` ranges (e.g. by `tenant_id` or `id % 4`), each with its own lease. |
| **Per-pod concurrency** | `max_concurrent_runs` per pod; runs beyond it wait for the next tick. |
| **Memory per run** | ≈ `(buffer + transform_workers + 2·load_workers + 2) × batch.size` records (plus one raw HTTP body for REST). Size `batch.size` to the pod memory limit. |
| **Scale-down interrupts runs** | Each removed pod drains: its runs stop between batches and resume elsewhere from the checkpoint. The HPA scales down slowly to limit this. |

## Sources

| What | Detail |
|---|---|
| Only **PostgreSQL / SQLite** and **REST/JSON** | No MySQL, SQL Server, Oracle, files (S3/CSV/Parquet), Kafka or GraphQL yet. New ones go behind the `Source` port. |
| RDBMS: one table/view, no free-form SQL | Use a view for joins ([details](sources/rdbms.md#joins-and-custom-sql-use-a-view)). |
| RDBMS: keyset needs a unique, NOT NULL, indexed key | A NULL key fails the run on purpose. |
| RDBMS offset mode | Slows down on deep offsets and drifts if rows change mid-run. |
| REST gaps | No `Link`/next-URL pagination, no last-id cursors, no templated body, no OAuth2 refresh, no custom TLS/mTLS, JSON only. See [REST limitations](sources/rest.md#limitations). |

## Transforms

| What | Detail |
|---|---|
| **Stateless, per-record only** | `select`, `rename`, `filter`, `cast`, `mask`. No joins/lookups, aggregation, cross-batch de-duplication, windowing, or record splitting/flattening. |
| **No expression language** | No computed fields (concat, arithmetic, conditionals) or nested-field access (`a.b.c`). Use a source view, a destination view, or a custom transform. |
| **Filtering changing fields loses updates** in incremental syncs | See [rule 3](sources/rdbms.md#3-load-the-delete-flag-never-filter-on-fields-that-can-change). Filter in a downstream view instead. |
| `cast` time parsing | Fixed layouts (RFC 3339, `YYYY-MM-DD[ HH:MM:SS]`), a custom Go `layout`, `unix` or `unix_ms`. Parsed times are normalised to UTC with microsecond precision. |
| `mask: hash` | HMAC-SHA256 when `salt` is set, plain SHA-256 otherwise. Unsalted hashes of low-entropy values (phone numbers, emails) can be brute-forced, so always set a secret `salt`. |

## Destinations

| What | Detail |
|---|---|
| Only **PostgreSQL / SQLite** tables | No warehouses (BigQuery, Snowflake, Redshift via COPY), object storage or HTTP sinks yet. |
| **No DDL / schema management** | Tables must exist. New source columns are ignored unless mapped in `columns`; mapping a missing column fails the run. |
| **No deletes** | Writes are insert/upsert only. Deletions must arrive as soft-delete updates. |
| One transaction per batch | Very large `batch.size` means long transactions on the destination. |
| Nested objects/arrays stored as JSON text | Use `jsonb` columns in PostgreSQL to query them. |
| In-batch duplicates | Collapsed by `conflict_keys`; the **last** occurrence wins. |
| Multi-table writes need **one connection** | `tables` writes several tables in one transaction on the same connection. Tables in different databases need separate pipelines (and aren't atomic together). |
| **Attribute tables are single-valued** | One row per entity and attribute name; no multi-valued attributes. Cleared values become `NULL` rows, and attributes removed from `fields` keep their old rows ([details](destinations/rdbms.md#rules)). |
| **No lookups of destination-generated ids** | Every table is keyed by record fields and static `values` (composite keys work). A child table can't reference a surrogate id generated by the destination (e.g. a `uuid` default). |

## State store and availability

| What | Detail |
|---|---|
| **The state store is a hard dependency** | No runs start while it is unreachable. Running runs abort once their lease can't be renewed within the TTL, and readiness fails. Use a highly available PostgreSQL. |
| **Leases use the database clock** | Pod clock skew doesn't matter, but the state database's own clock must be monotonic (don't step it backwards). |
| **Lease TTL trade-off** | A crashed pod's run is picked up only after `lease_ttl` (default 30s). Shorter TTLs fail over faster but are more sensitive to store latency and GC pauses. |
| **SQLite state store is single-host only** | Fine for local runs and tests, never for multiple hosts. |
| **`etl_runs` grows forever** | One row per executed slot; there is no automatic cleanup ([recipe](#operational-recipes)). |

## Configuration and operations

| What | Detail |
|---|---|
| **Hot reload only with database definitions** | With `definitions.source: database` (the console/API), edits reach every worker within `poll_interval`, and only the changed pipeline's run is drained. In file mode, changes still need a restart (a rollout in K8s). Settings in the worker file itself (engine, store, auth) always need a restart. |
| **Changing a pipeline's key or source invalidates its checkpoint** | The checkpoint isn't tied to the config that produced it. If the **number** of `key_columns` changes, the run fails with a clear error. If you swap keys but keep the count (e.g. `[updated_at, id]` → `[created_at, id]`), or point the pipeline at a different table, the old values are reused and the run **resumes from a meaningless position**. Always [reset the checkpoint](#operational-recipes) after changing `table`, `key_columns` or `mode`. |
| **Renaming a pipeline `id` starts from scratch** | State is keyed by `id`; the new id has no checkpoint or run history. |
| **Global roles only** | The console and admin API have four global roles; there are no per-pipeline or per-connection permissions. Anyone with ADMIN can edit every definition. |
| **No definition history** | Edits are audited (who, what, version), but previous versions of a definition are not kept for diff or rollback. Use `GET /export` in Git if you need history. |
| **`ETL_*` env names / `etl_*` tables** | Kept from before the rename to `eztl`, for compatibility. |

## Observability

| What | Detail |
|---|---|
| Metrics | Counters and gauges per replica (runs, records, batches, lease contention). No latency histograms; no per-stage timings. |
| No distributed tracing | Logs are structured JSON with `pipeline`, `run_key`, `token`, `instance` for correlation. |
| No built-in alerting | Suggested alerts: no `succeeded` run for a pipeline within N× its interval; `etl_runs_finished_total{status="failed"}` increasing. |

## Security

| What | Detail |
|---|---|
| `where` is raw SQL | It's trusted operator configuration. Anyone who can edit the config can run SQL as the source user, so use a read-only database role. |
| Secrets | Connection credentials (`dsn`, `auth.*`, `secret_headers`, `secret_query`) and named secrets (`${secret:name}` in specs) managed through the API are envelope-encrypted (AES-256-GCM) with `ETL_CRYPTO_KEY`; losing that key makes them unrecoverable. Plain `headers`/`query` and the rest of a pipeline spec are not secret and are shown to every role. Config-file secrets come from the environment or `VAR_FILE` files. There's no direct secret-manager integration (use K8s Secrets / External Secrets). |
| Outbound requests from the admin API | "Test connection" and "Preview" make the admin API connect to the configured database/URL. Only ADMINs can do this, but network policy should limit where the admin pod may connect (server-side request forgery). |
| Local tokens in browser storage | Local-account sessions are kept in `localStorage` (as in Easy NGINX Admin) so they survive reloads; the console's strict CSP is the mitigation. OIDC tokens stay in memory. |
| Error snippets | REST errors include up to 512 bytes of the response body; DB errors include the driver message. |
| Checkpoints hold key values in plain text | E.g. the last `updated_at`/`id`. Restrict access to the state schema. |

## Platform support

- Release binaries are built for Linux, macOS and Windows on amd64 and arm64. CI **tests** run on Linux only, and the Windows/macOS builds are only compile-checked.
- The container image is Linux (amd64/arm64), distroless, non-root, with a read-only root filesystem.

## Operational recipes

Run these against the state database. Table names assume the default `table_prefix: etl_`.

```sql
-- Health: latest run per pipeline
SELECT DISTINCT ON (pipeline_id) pipeline_id, run_key, status, attempt, owner, records_in, last_error
FROM etl_runs ORDER BY pipeline_id, scheduled_at DESC;

-- Who holds which lease right now
SELECT name, holder, fencing_token,
       to_timestamp(expires_at / 1000.0) AS expires_at
FROM etl_leases WHERE expires_at > EXTRACT(EPOCH FROM now()) * 1000;

-- Re-run a slot (e.g. after fixing data): delete its record, then run `eztl -once`
-- (current slot) or wait for the scheduler (slot must still be within misfire_grace).
DELETE FROM etl_runs WHERE run_key = 'orders-sync@2026-12-16T10:00:00Z' AND status <> 'running';

-- Full reload of an incremental pipeline: reset its checkpoint.
-- Do this while the pipeline has no running run (check etl_runs / etl_leases first).
DELETE FROM etl_checkpoints WHERE pipeline_id = 'orders-sync';

-- Retention: keep 30 days of run history
DELETE FROM etl_runs
WHERE status IN ('succeeded', 'failed')
  AND scheduled_at < (EXTRACT(EPOCH FROM now() - interval '30 days') * 1000)::bigint;
```
