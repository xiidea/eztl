# Console and admin API

Easy ETL can be run entirely from a YAML file, or managed through a web console backed by a REST
API. With the console:

- **connections** (databases and HTTP APIs) and **pipelines** live in the state database. Secrets
  are encrypted at rest and never shown again.
- **workers hot-reload** every change within a few seconds, with no rollout. Only the changed
  pipeline's in-flight run is drained, and it resumes from its checkpoint.
- you can **validate** a pipeline against the real adapters, **preview** its first batch through
  the transforms, **run it now**, follow its runs, reset its checkpoint, and watch workers and
  system health.

```
 browser ──▶ console (nginx, eztl-web) ──▶ admin API (eztl admin) ──▶ state DB ◀── workers (eztl)
```

The admin API and the workers never talk to each other; they share only the state database.

| Guide | |
|---|---|
| [Getting started](#getting-started) | Run everything locally with Docker Compose |
| [Configuration](#configuration) | The worker/admin config file, environment variables, secret files |
| [Kubernetes](#kubernetes) | Deploy the console, API and workers |
| [Moving from YAML](#moving-from-yaml) | Import an existing config file |
| [Operations](#operations) | Encryption keys, backups, scaling |
| [Authentication and roles](auth.md) | Local accounts, OIDC/Keycloak, roles |
| [API reference](api.md) | Endpoints, conventions, problem types |

## Getting started

```bash
cd deploy/docker
./generate-secrets.sh                       # creates ./secrets (once)
docker compose up --build -d
```

This starts PostgreSQL (with a demo `app.orders` table), the admin API on `:8090`, the console on
**http://localhost:8080**, three workers, and a one-shot `seed` that imports a demo connection pair
and the `orders-sync` pipeline.

1. Sign in as `admin` with the password in `secrets/bootstrap_password`. You'll be asked to
   choose a new one.
2. **Dashboard**: `orders-sync` runs every 15 seconds on one of the three workers.
3. **Connections → New connection**: add an HTTP API (base URL + auth), then click
   **Test connection**.
4. **Pipelines → New pipeline**: build it in the form or paste YAML. Click **Validate**, then
   **Preview data**, then **Save**. Workers start it within seconds.
5. **Run now** on the pipeline page, and watch the run appear.
6. Stop a worker (`docker compose stop eztl`): its pipelines move to the others.

With Keycloak:

```bash
ETL_AUTH_OIDC_ENABLED=true OIDC_AUTHORITY=http://localhost:8081/realms/eztl \
  docker compose --profile oidc up -d
```

The console then offers "Sign in with your organisation account". The demo users are `alice`
(SUPER_ADMIN), `adam` (ADMIN), `oscar` (OPERATOR) and `rita` (READ_ONLY); each password is
`<username>-dev-password`.

## Configuration

Workers and the admin API read the same kind of config file. It holds only what can't live in the
database: how to reach the state store, and how to authenticate.

```yaml
engine:
  tick_interval: 5s
  max_concurrent_runs: 4
store:
  connection: state
definitions:
  source: database        # workers load connections/pipelines from the database
  poll_interval: 5s       # how quickly changes reach workers
connections:
  state: { type: postgres, dsn: "${ETL_STATE_DSN}" }
admin:                    # used by `eztl admin`
  http_addr: ":8090"
  cors_origins: []        # only needed when the console is served from another origin
auth:
  local_enabled: true
  jwt_secret: "${ETL_AUTH_JWT_SECRET}"
  oidc_enabled: false
```

- **`${VAR}` and `VAR_FILE`.** Any `${VAR}` that isn't set is read from the file named by
  `VAR_FILE`, the Docker/Kubernetes secret-file convention. Secrets can therefore be mounted as
  files rather than passed in the environment.
- **Encryption key.** `ETL_CRYPTO_KEY` (or `ETL_CRYPTO_KEY_FILE`) is 32 random bytes in base64
  (`openssl rand -base64 32`). The admin API needs it to store secrets and workers need it to read
  them, so it must be **the same everywhere**. For rotation, `ETL_CRYPTO_KEYS="k2:<new>,k1:<old>"`
  encrypts with `k2` and still reads `k1`.
- **Secrets.** Connection credentials are typed into the connection (`auth`, `secret_headers`,
  `secret_query`, the DSN). Anything else sensitive that a pipeline needs, such as a hashing salt,
  goes under **Secrets** and is referenced as `${secret:name}`. Values are encrypted, write-only,
  and rotating one reloads the pipelines that use it.
- **Read-only connections.** `read_only: true` makes a connection source-only. Destinations
  refuse it at validation time, the database session itself is read-only, and making a connection
  read-only while a pipeline writes to it is refused with a list of the affected pipelines. HTTP
  connections are always read-only.
- **File-defined connections.** Connections in the file (at least the state store) stay available
  to pipelines and appear read-only in the console. A database connection with the same name is
  ignored.

## Kubernetes

`kubectl apply -k deploy/k8s` deploys:

| Workload | Image | Notes |
|---|---|---|
| `eztl` (workers) | `ghcr.io/xiidea/eztl` | HPA, PDB, `definitions.source: database` |
| `eztl-admin` | `ghcr.io/xiidea/eztl` (`args: [admin]`) | 2 replicas, PDB, stateless |
| `eztl-web` | `ghcr.io/xiidea/eztl-web` | Unprivileged nginx, strict CSP |
| Ingress | — | One host: `/api` → admin, `/` → console (no CORS) |
| NetworkPolicies | — | Default-deny ingress; ingress controller → admin/web; monitoring → workers |

Before applying, replace the two Secret templates in `secret.yaml` (ideally with External Secrets):

- `eztl-secrets` (state DSN and crypto key) is shared by workers and admin.
- `eztl-admin-secrets` (JWT secret, bootstrap admin, import-only DSNs) is admin-only.

Then set the Ingress host and TLS secret. To load the example definitions:

```bash
kubectl -n eztl exec deploy/eztl-admin -- /eztl import -f /etc/eztl/definitions.yaml
```

## Moving from YAML

Turn an existing file-mode deployment into a console-managed one without downtime:

1. Deploy the admin API against the same state database. Its migrations are additive.
2. Import your current config: `eztl import -config worker.yaml -f old-config.yaml`. Add
   `-dry-run` first. Connections already defined in `worker.yaml` (the state store) are skipped.
   Everything is validated before anything is written.
3. Switch workers to `definitions.source: database` and remove `pipelines:` (and the imported
   connections) from their config. Roll them out.

Pipeline ids are kept, so run history and checkpoints carry over and incremental sync resumes
where it was. `eztl export` (or **Import / export** in the console) writes the definitions back to
YAML for Git, without secrets.

## Operations

- **Back up `ETL_CRYPTO_KEY` separately from database backups.** Without it, stored connection
  secrets cannot be decrypted. Put it in your secret manager, not in the database backup.
- **Scaling.** Admin replicas are stateless (they share the JWT secret). Workers scale as before:
  each pipeline runs on exactly one worker at a time.
- **Monitoring.** **System** lists workers with their last heartbeat, active runs, loaded
  definitions revision, and any definitions they couldn't load (e.g. a connection whose secret
  can't be decrypted). A worker not seen for 60 seconds is shown as stale.
- **Audit.** Every definition change, run request, password change and failed login is recorded
  (actor, action, target, version). Secret values never are.
