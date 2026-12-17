# Easy ETL

[![CI](https://github.com/xiidea/eztl/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/xiidea/eztl/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/xiidea/eztl?sort=semver)](https://github.com/xiidea/eztl/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/xiidea/eztl.svg)](https://pkg.go.dev/github.com/xiidea/eztl)

**Easy ETL** (`eztl`) — https://github.com/xiidea/eztl


Easy ETL is a production-grade, declarative ETL engine in Go. It runs as many interchangeable replicas on Kubernetes (HPA/KEDA) or Docker **without double-executing scheduled runs**, and protects upstream and downstream systems with bounded streaming, connection caps, rate limits and jittered retries.

* **Exactly-one execution per schedule slot.** PostgreSQL lease rows with fencing tokens (DB clock, heartbeat renewal), plus deterministic `run_key = pipeline@slot` run records and fenced checkpoints.
* **Crash-safe.** Checkpoints track the contiguous loaded watermark, destinations write with idempotent upserts, and SIGTERM drains gracefully: in-flight batches finish and another replica resumes the run.
* **Backpressure.** Pull-based sources and bounded channels between extract → transform → load, ordered parallel transforms, configurable batch, worker and pool sizes, token-bucket limits, `Retry-After` aware retries.
* **Hexagonal.** Sources, transforms, destinations and the state store are ports. New adapters are one interface plus one `Register` call.
* **Console and admin API.** Manage connections (databases and HTTP APIs, with encrypted write-only secrets) and pipelines from an Angular console or a REST API. Workers hot-reload changes in seconds. Includes validate, preview, run now, run history, worker health, audit log, local accounts and OIDC sign-in. See [docs/admin](docs/admin/README.md).

## Documentation

| Document | Contents |
|---|---|
| [docs/admin/README.md](docs/admin/README.md) | **Console and admin API**: getting started, configuration, Kubernetes, moving from YAML |
| [docs/admin/auth.md](docs/admin/auth.md) | Local accounts, OIDC/Keycloak, roles |
| [docs/admin/api.md](docs/admin/api.md) | REST API reference and problem types (OpenAPI at `/api/v1/openapi.yaml`) |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Design rationale, anti-double-execution protocol, backpressure, failure matrix |
| [docs/sources/rdbms.md](docs/sources/rdbms.md) | RDBMS source: keyset/offset, **soft-delete sync pattern**, views, protecting the source |
| [docs/sources/rest.md](docs/sources/rest.md) | REST source: every option, pagination strategies, auth, retries, recipes, troubleshooting |
| [docs/destinations/rdbms.md](docs/destinations/rdbms.md) | RDBMS destination: write modes, **several tables in one transaction**, **key/value attribute tables** |
| [docs/LIMITATIONS.md](docs/LIMITATIONS.md) | **What it doesn't do yet**, with workarounds and operational SQL recipes |

## Install

```bash
go install github.com/xiidea/eztl/cmd/eztl@latest     # binary: eztl
docker pull ghcr.io/xiidea/eztl:latest                # linux/amd64, linux/arm64
```

Prebuilt binaries for Linux, macOS and Windows (amd64 and arm64) are attached to each
[GitHub release](https://github.com/xiidea/eztl/releases), with `checksums.txt`.

Or from source:

```bash
git clone https://github.com/xiidea/eztl && cd eztl && make build   # ./bin/eztl
```

## Layout

```
eztl/
├── cmd/eztl/                            # worker (default) | admin | import | export | -once | -validate
├── internal/
│   ├── domain/                          # Record, Batch, Cursor, Run, Lease, Checkpoint, error classes
│   ├── ports/                           # Source/Stream, Transformer, Destination, Lease/Run/CheckpointStore
│   ├── registry/                        # generic name -> factory registry
│   ├── engine/                          # Scheduler (lease+claim), Executor (bounded pipeline), lease guard
│   ├── schedule/                        # cron / epoch-aligned interval -> deterministic slots
│   ├── config/                          # YAML + ${ENV} interpolation + ETL_* overrides + validation
│   ├── app/                             # worker runtime: wiring, hot reload, pool GC, heartbeats, preview
│   ├── definitions/                     # connections/pipelines in the state DB (encrypted secrets), file/db sources
│   ├── service/                         # validate / import / export use cases (CLI + API)
│   ├── admin/                           # admin REST API, OpenAPI spec
│   │   └── auth/                        # local accounts (bcrypt, HS256) + OIDC, roles, revocation
│   ├── adapters/
│   │   ├── sqldb/                       # dialects (postgres, sqlite), error classification, key codec
│   │   ├── store/sqlstore/              # leases, runs, checkpoints (fenced)
│   │   ├── source/rdbmssource/          # keyset (incremental) & offset pagination
│   │   ├── source/restsource/           # page/offset/cursor pagination, auth, rate limit, Retry-After
│   │   ├── destination/rdbmsdest/       # chunked multi-row insert / upsert / insert_ignore, tx per batch
│   │   └── transform/                   # select, rename, filter, cast(+defaults), mask
│   ├── platform/                        # retry, ratelimit, secrets (AES-GCM envelope), metrics, httpserver
│   └── testutil/                        # SQLite/Postgres stores, in-memory source/destination fakes
├── test/integration/                    # end-to-end through the real composition root
├── web/                                 # Angular 21 + Tailwind console (Dockerfile, nginx, runtime config.js)
├── configs/{example,local-sqlite}.yaml
├── deploy/
│   ├── docker/{docker-compose.yml,config.yaml,demo-definitions.yaml,init.sql,generate-secrets.sh,keycloak/}
│   └── k8s/{configmap,secret,deployment,admin,web,ingress,networkpolicy,hpa,pdb,...}.yaml
│       └── optional/keda-scaledobject.yaml
├── docs/ARCHITECTURE.md
├── Dockerfile  Makefile
```

## Testing

```bash
make test               # unit + SQLite end-to-end tests
make test-race          # same with -race (lease contention, parallel pipeline stages)
make test-integration   # starts a throwaway Postgres in Docker, runs everything with
                        # -race -tags integration and ETL_TEST_POSTGRES_DSN set
```

| Area | Tests |
|---|---|
| Registry / interfaces | `internal/registry` |
| Transform pipelines | `internal/adapters/transform`: each transform, error modes, chain composition |
| Rate limiting, retry, backoff | `internal/platform/{ratelimit,retry}`: QPS bound across goroutines, jitter bounds, Retry-After, fail-fast |
| Backpressure & batching | `internal/engine/executor_test.go`: bounded extracted-ahead count, ordered parallel transforms, contiguous checkpoint watermark, drain, lease loss |
| Config validation | `internal/config`: interpolation, overrides, strict keys, aggregated errors; example and ConfigMap configs stay valid |
| **Concurrency / double execution** | `internal/adapters/store/sqlstore` (24 goroutines race for one lease → exactly one winner; zombie fencing) and `internal/engine/scheduler_test.go` (8 replicas × 6 slots × 2 waves → each slot executes once; crashed-owner takeover; SIGTERM interrupt + resume) |
| Adapters | RDBMS keyset/offset/composite keys, REST page/cursor/429/limits, destination upsert/dedupe/version/atomicity |
| End-to-end | `test/integration`: 3 replicas RDBMS→RDBMS with incremental rows (asserts every source row is extracted exactly once across all runs); REST→RDBMS `-once` with a transient 503; **Postgres**: 4 replicas, composite keyset, parallel loads with `version_column`, upstream updates |

Store and scheduler contention tests automatically add a `postgres` sub-test when `ETL_TEST_POSTGRES_DSN` is set:

```bash
ETL_TEST_POSTGRES_DSN='postgres://etl:etl@127.0.0.1:55432/etl?sslmode=disable' go test -race -tags integration ./...
```

## Running locally

```bash
make seed-sqlite        # ./data/source.db (5000 orders) + ./data/warehouse.db
make validate           # deep-validate config and adapter options (no network)
make run-local          # one instance, http://127.0.0.1:8080/{healthz,readyz,metrics}
make run-replicas       # three processes sharing the SQLite state store
ETL_CONFIG=configs/local-sqlite.yaml ./bin/eztl -once   # run current slots once and exit
```

### Console, admin API and multiple workers with Docker

```bash
deploy/docker/generate-secrets.sh   # once
make compose-up         # Postgres (20k demo orders) + admin API + console (http://localhost:8080) + 3 workers
# sign in as "admin" with the password in deploy/docker/secrets/bootstrap_password
docker compose -f deploy/docker/docker-compose.yml exec postgres \
  psql -U etl -d etl -c "SELECT run_key, status, owner, attempt, records_in FROM etl_runs ORDER BY 1"
docker compose -f deploy/docker/docker-compose.yml up -d --scale eztl=5   # scale freely

# Soft deletes and status changes propagate on the next run (10s lag + 15s schedule):
docker compose -f deploy/docker/docker-compose.yml exec postgres psql -U etl -d etl -c \
  "UPDATE app.orders SET deleted_at = now() WHERE id <= 100"
docker compose -f deploy/docker/docker-compose.yml exec postgres psql -U etl -d etl -c \
  "SELECT count(*) FILTER (WHERE deleted_at IS NOT NULL) AS deleted, (SELECT count(*) FROM analytics.orders_current) AS live FROM analytics.orders"
make compose-down
```

The host port for the demo Postgres is `5433` (override with `ETL_DEMO_PG_PORT`).

## Deploying to Kubernetes

1. Set image tags for `ghcr.io/xiidea/eztl` and `ghcr.io/xiidea/eztl-web` in `deploy/k8s/kustomization.yaml`.
2. Provide secrets. `deploy/k8s/secret.yaml` holds two **templates** (`eztl-secrets` for workers and admin, `eztl-admin-secrets` for admin only). In production, source them from External Secrets/Sealed Secrets and drop the file from the kustomization.
3. Set the Ingress host and TLS secret in `deploy/k8s/ingress.yaml`.
4. `kubectl apply -k deploy/k8s`, sign in to the console as the bootstrap admin, and create connections and pipelines there (or `eztl import` the example `definitions.yaml`). See [docs/admin](docs/admin/README.md#kubernetes).

What the manifests set up:

* **Deployment**: `terminationGracePeriodSeconds: 60` (> `shutdown_timeout: 45s`), `POD_NAME` as the lease holder id, startup/liveness (`/healthz` detects a stalled scheduler loop) and readiness (`/readyz`: store reachable and not draining) probes, restricted security context, read-only rootfs, zone/host spread, `maxUnavailable: 0`.
* **HPA** (`autoscaling/v2`): CPU and memory, fast scale-up, slow scale-down (each scale-down interrupts runs, which then resume elsewhere).
* **PDB**: `minAvailable: 1`.
* **KEDA** (optional, instead of the HPA): scales on running and retrying runs queried from the state store.

Scaling is always safe for correctness. Replicas only add capacity: at most one run per pipeline is active cluster-wide, and at most `max_concurrent_runs` per pod.

## Configuration

See [`configs/example.yaml`](configs/example.yaml) for every option with comments. Key points:

* `${VAR}` / `${VAR:-default}` are expanded in values (not comments), `$$` escapes `$`. An unset variable with no default is a startup error.
* Overrides: `ETL_INSTANCE_ID` (else `POD_NAME`, else hostname), `ETL_HTTP_ADDR`, `ETL_LOG_LEVEL`, `ETL_TICK_INTERVAL`, `ETL_MAX_CONCURRENT_RUNS`, `ETL_SHUTDOWN_TIMEOUT`, `ETL_LEASE_TTL`, `ETL_CONN_<NAME>_DSN`.
* Unknown keys are rejected everywhere (typos fail fast). All errors are reported at once.

| Pipeline section | Purpose |
|---|---|
| `schedule` | `cron` (+`timezone`) **or** `interval` |
| `misfire_grace`, `max_attempts`, `run_timeout`, `run_retry_delay` | run-level policy |
| `batch` | `size`, `buffer`, `transform_workers`, `load_workers` |
| `retry` | per-operation backoff (`max_attempts`, `initial_backoff`, `max_backoff`, `multiplier`, `max_retry_after`) |
| `source` | `type: rdbms` ([reference](docs/sources/rdbms.md)) or `type: rest` ([reference](docs/sources/rest.md)) |
| `transforms[]` | `select`, `rename`, `filter`, `cast`, `mask` |
| `destination` | `type: rdbms` ([reference](docs/destinations/rdbms.md)): `table`, `columns` {column: field}, `mode: upsert|insert_ignore|insert`, `conflict_keys`, `update_columns`, `version_column`, `run_key_column`, `values` (static columns), `chunk_size`, `statement_timeout`, `rate_limit`; `tables` to write several tables in one transaction; `attributes` for key/value rows |

## CI and releases

* **CI** (`.github/workflows/ci.yml`) runs on every push to `main` and on pull requests: gofmt, `go mod tidy` drift,
  `go vet`, cross-compiling all release targets, unit and SQLite tests with `-race`, PostgreSQL integration tests
  (Postgres service container, `-tags integration`) and a multi-arch Docker build (not pushed).
* **Release** (`.github/workflows/release.yml`) runs when a `vX.Y.Z` tag is pushed. It reruns CI as a gate, then:
  * GoReleaser builds `eztl` for linux/darwin/windows × amd64/arm64 and publishes a GitHub release with archives,
    checksums and a changelog. Tags like `v1.0.0-rc.1` are marked as pre-releases.
  * It pushes a multi-arch image to `ghcr.io/xiidea/eztl` tagged `X.Y.Z`, `X.Y`, `X` and `latest`, with a
    build-provenance attestation. Pre-releases get only `X.Y.Z`; `v0.x` releases skip the `X` tag.

```bash
git tag -a v0.1.0 -m "Easy ETL v0.1.0" && git push origin v0.1.0
```

## Extending

```go
type S3Source struct{ /* ... */ }
func (s *S3Source) Open(ctx context.Context, from domain.Cursor) (ports.Stream, error) { /* ... */ }
func (s *S3Source) CursorScope() domain.CursorScope { return domain.ScopePipeline }

reg := app.DefaultRegistry()
reg.Sources.MustRegister("s3", func(bc ports.BuildContext, raw map[string]any) (ports.Source, error) {
    var cfg s3Config
    if err := confutil.Decode(raw, &cfg); err != nil { return nil, err }
    return newS3Source(cfg)
})
```

Contracts: `Stream.Next` must not advance on error (so the engine can retry it), and `Destination.Write` must be idempotent. Mark errors with `domain.Retryable(err, retryAfter)` or `domain.Permanent(err)`. Adding a SQL dialect (e.g. MySQL) means implementing `sqldb.Dialect`.

## Observability

`GET /metrics` exposes these in Prometheus text format: `etl_runs_started_total`, `etl_runs_finished_total{status}`, `etl_run_duration_seconds_total`, `etl_active_runs`, `etl_lease_contended_total`, `etl_records_extracted_total`, `etl_records_loaded_total`, `etl_batches_committed_total`. Logs are structured JSON with `pipeline`, `run_key`, `token` and `instance`. The `etl_runs` table is a queryable audit log (owner, attempt, status, error, counts).
