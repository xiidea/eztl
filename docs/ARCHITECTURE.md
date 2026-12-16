# Easy ETL (eztl) — Architecture & Design Notes

## 1. Sense check

**Goal.** A declarative ETL engine that runs as N interchangeable replicas
(Kubernetes Deployment + HPA/KEDA, or `docker compose --scale`), where any
replica may appear, disappear or be evicted at any time, and yet:

* each scheduled slot of each pipeline executes **once** (no parallel duplicates, no re-run after success);
* a crash or eviction mid-run never corrupts data and never skips data;
* sources and destinations are protected from overload by bounded memory, bounded connections and rate limits.

**Assumptions (adjustable).**

| Topic | Default | How to change |
|---|---|---|
| State store | PostgreSQL tables (`etl_leases`, `etl_runs`, `etl_checkpoints`); SQLite for local/tests | `store.connection` → any connection with a supported dialect |
| Time source for leases | **DB clock** (`clock_timestamp()`), never pod clocks | — |
| Schedule granularity | cron (5 or 6 fields, seconds optional, timezone) or epoch-aligned `interval` ≥ 1s; replicas tick every `tick_interval` (5s) | `engine.tick_interval` |
| Misfire policy | *coalesce*: only the latest slot within `misfire_grace` runs; older missed slots are skipped | `misfire_grace` |
| Delivery semantics | At-least-once between checkpoints, made **effectively-once** by idempotent upserts keyed on `conflict_keys` | `destination.mode`, `conflict_keys`, `version_column` |
| Upsert key semantics | `conflict_keys` must be a UNIQUE/PK constraint on the destination; last occurrence wins within a batch | — |
| Cursor scope | keyset sources: pipeline-scoped (incremental across runs); offset/REST: run-scoped (resume only the same `run_key`) | `source.cursor_scope` |
| Ordering | Strict extraction order with `load_workers: 1` (default), even with parallel transforms | `load_workers > 1` + `version_column` |

**Flagged choices you may want to revisit.**

1. *Keyset on `updated_at`*: long-running upstream transactions can commit rows with an older `updated_at` after the cursor passed it. Add a lag predicate in `where` (e.g. `updated_at < now() - interval '2 minutes'`). See the [soft-delete sync pattern](sources/rdbms.md#soft-deletes) and [LIMITATIONS.md](LIMITATIONS.md).
2. *Missed cron slots are coalesced*, not back-filled. A catch-up/back-fill mode would iterate slots between the last succeeded slot and now.
3. *Destination fencing* is by idempotency (upsert) + a local lease check before each batch, not by a token stored in the destination. If your destination is the same DB as the state store you can add a token predicate; most warehouses don't need it.
4. *SQLite as a state store* is for single-host use (tests, laptop, several processes on one machine). Use PostgreSQL for anything multi-host.

## 2. Stack evaluation

| | Go ✅ | Python asyncio | TypeScript/Node | Spring Boot Native |
|---|---|---|---|---|
| Concurrency model | goroutines + bounded channels = backpressure by construction | single-threaded loop; GIL limits CPU-bound transforms | single-threaded; worker_threads awkward | virtual threads good; reactive stacks complex |
| Footprint / cold start | ~20 MB static distroless image, ~10–30 MB RSS, ms start | 150 MB+ images, slower start | ~100 MB images | small RSS native, but long, fragile GraalVM builds (reflection config) |
| Cancellation | `context.Context` everywhere | `asyncio` cancellation is easy to swallow | AbortController, inconsistent in libs | interrupt/reactive cancellation |
| Correctness tooling | `-race` detector, static binary | none for data races | none | jcstress (separate) |
| DB drivers | pgx (best-in-class), pure-Go SQLite | SQLAlchemy async, mature | mixed quality | JDBC, mature (ShedLock exists) |

**Recommendation: Go.** It gives the cleanest mapping of the backpressure design onto language primitives, the smallest operational footprint for HPA-driven churn, and the race detector to prove the concurrency claims in CI.

## 3. Hexagonal layout

```
                ┌──────────────────────── app (composition root) ───────────────────────┐
 config ───────▶│ registry: name → factory   (sources, transforms, destinations)         │
 (YAML + env)   └──────────┬─────────────────────────────────────────────────────────────┘
                           ▼
      ┌──────────── engine (domain orchestration; imports only ports/domain) ─────────────┐
      │ Scheduler: tick → slot → lease → claim → Executor → finish → release               │
      │ Executor : extract ─▶ transform×N ─▶ sequencer ─▶ load×M ─▶ committer               │
      └───────┬──────────────────┬──────────────────┬──────────────────┬──────────────────┘
          ports.Source     ports.Transformer   ports.Destination   ports.StateStore
              ▲                  ▲                  ▲              (Lease/Run/Checkpoint)
   rdbmssource, restsource   transform/*        rdbmsdest           sqlstore (pg/sqlite)
```

Adding an adapter = implement the port + `Register("name", Factory)`. The engine loops never change.

## 4. Anti-double-execution protocol

For every pipeline, on every tick, each replica computes the same `slot` and `run_key = "<pipeline>@<slot UTC RFC3339>"`. Then:

1. **Cheap read.** `GetRun(run_key)`: if `succeeded`, or `failed` with attempts exhausted → skip (cached locally afterwards).
2. **Lease.** One atomic statement:
   ```sql
   INSERT INTO etl_leases (name, holder, fencing_token, expires_at, acquired_at)
   VALUES ($1, $2, 1, NOW_MS + $3, NOW_MS)
   ON CONFLICT (name) DO UPDATE SET holder = excluded.holder,
          fencing_token = etl_leases.fencing_token + 1, expires_at = excluded.expires_at, ...
   WHERE etl_leases.expires_at <= NOW_MS
   RETURNING fencing_token
   ```
   Under concurrent inserts PostgreSQL serialises on the row, so exactly one contender gets a row back. **The token strictly increases on every ownership change** and is never reset (release only sets `expires_at = 0`).
3. **Claim.** Conditional upsert on `etl_runs(run_key PK)`:
   `WHERE status <> 'succeeded' AND fencing_token < :new_token AND not_before <= now AND (status = 'interrupted' OR attempt < :max_attempts)`.
   A succeeded run can never be re-opened. A crashed owner's `running` row can be taken over only by a *newer* lease holder. `interrupted` (graceful drain) does not consume an attempt.
4. **Execute** with a heartbeat that renews every TTL/3. The guard keeps a *local, monotonic-clock* deadline (`last renew sent + TTL − TTL/5`). The loader checks it before every batch. Renewal rejected, or deadline passed without renewal → the run context is cancelled with `ErrLeaseLost`.
5. **Fenced writes.** `SaveCheckpoint` and `FinishRun` run in a transaction that first does `UPDATE etl_leases SET fencing_token = fencing_token WHERE name = ? AND fencing_token = :mine`. That takes the row lock and proves the token is still current. A paused/partitioned zombie therefore gets `ErrFenced` and cannot move the checkpoint or mark the run.
6. **Finish + release** so the next slot (or another replica) can proceed immediately.

**Why both a lease and a run record?** The lease gives mutual exclusion *now* (no parallel duplicates). The run record gives idempotency *over time* (no re-execution after success, bounded retries, survivable crashes).

### Failure matrix

| Event | Outcome |
|---|---|
| Two replicas tick at the same instant | One wins the lease; the other gets `skipped_busy` |
| New pod after scale-up sees an already-succeeded slot | `skipped_done` (cheap read) |
| `SIGTERM` (rollout, scale-down, node drain) | Stop claiming; extraction stops between batches; in-flight batches load and checkpoint; run → `interrupted`; lease released; another replica resumes from the checkpoint at once. Hard-cancel after `shutdown_timeout`. |
| `SIGKILL`/OOM/node loss mid-run | Lease expires after TTL; another replica claims (token+1, attempt+1) and resumes from the last checkpoint; batches after it are replayed idempotently |
| Long GC pause / network partition of the owner | Local deadline cancels the run; any late checkpoint/finish is rejected by fencing; late destination batch writes are idempotent upserts (and `version_column` makes them monotonic) |
| Transient errors (429/5xx/deadlock/conn reset) | Per-operation retry, exponential backoff + full jitter, honours `Retry-After` |
| Permanent errors (4xx, schema, constraint) | Fail fast; run `failed`; re-claimable after `run_retry_delay·2^(attempt-1)` until `max_attempts` |

## 5. Backpressure & load protection

```
extract ──jobs(buffer)──▶ transform × N ──(per-batch future)──┐
   └────order(buffer+N)──────────────────────────────────────┴─▶ sequencer ──loads(M)──▶ load × M ──acks──▶ committer
```

* **Pull-based source.** Nothing is fetched until there is room in both `jobs` and `order`. A slow destination fills the channels and stalls the extractor, so no unbounded buffering. Peak in-memory records per run ≈ `(buffer + N + 2M + 2) × batch.size` (asserted in `TestExecutorBackpressureBoundsInflight`).
* **Ordered parallel transforms.** `order` carries futures in extraction order, so N transform workers can't reorder loads and memory stays bounded (no reorder map).
* **Contiguous checkpoint watermark.** The committer only persists the cursor of the highest *contiguous* loaded batch, so a crash never skips unloaded data, even with M parallel loaders. If a stage fails, progress already loaded is still checkpointed.
* **Connection limits** per named connection (`max_open_conns`, `max_idle_conns`, lifetimes), shared by all pipelines using it.
* **Rate limits** (token bucket) per source (queries/requests per second) and per destination (transactions per second). The lease makes a pipeline single-active cluster-wide, so a per-pipeline limit is a **global** limit regardless of replica count.
* **Cluster concurrency** = replicas × `max_concurrent_runs`, and no more than one active run per pipeline.
* **HTTP**: `MaxConnsPerHost`, per-request timeouts, `max_response_bytes`, `max_pages`.
