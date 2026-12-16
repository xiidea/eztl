# Admin API

`eztl admin` serves a JSON REST API at `/api/v1`. The console uses it, and so can scripts and CI.
The machine-readable contract is the OpenAPI 3.1 document at
[`/api/v1/openapi.yaml`](../../internal/admin/openapi.yaml), served by every admin instance.

- [Authentication](#authentication)
- [Conventions](#conventions)
- [Endpoints](#endpoints)
- [Examples](#examples)
- [Problem types](#problem-types)

## Authentication

Every endpoint except `GET /auth/methods`, `POST /auth/login`, `GET /openapi.yaml`, `/healthz`
and `/readyz` needs `Authorization: Bearer <token>`. The token comes from a local account
(`POST /auth/login`) or from your OIDC provider. See [authentication and roles](auth.md).

## Conventions

- **JSON in, JSON out.** Request bodies are strict: unknown fields are rejected.
- **Definitions use config-file field names.** A connection's `config` and a pipeline's `spec`
  have exactly the shape of the YAML config (`base_url`, `max_open_conns`, `interval: 30s`, ...).
  A pipeline built from the API is interpreted exactly like the same pipeline in a file.
- **Optimistic concurrency.** `GET` returns an `ETag` (`"v3"`). Send it back as `If-Match` on
  `PUT`/`DELETE` and enable/disable. If someone else changed the definition in between, you get
  `409` ([version-conflict](#version-conflict)) instead of silently overwriting their change.
  Without `If-Match` the write is unconditional.
- **Secrets are write-only.** `dsn`, `auth.token`, `auth.password`, `auth.value` and every entry
  of `secret_headers` / `secret_query` are encrypted before they are stored and never returned.
  Responses only report which are set (`"secrets": {"auth.token": true,
  "secret_headers.X-Api-Key": true}`). On update, omit a secret to keep it, or name it in
  `clearSecrets` to remove it.
- **Named secrets** hold other sensitive values (e.g. a hashing salt). Pipeline specs reference
  them as `${secret:name}`, and workers resolve them when loading the pipeline, so specs never
  contain the value. Because a spec is readable by every role, inline REST `auth` and literal
  `mask` salts are rejected with [validation](#validation).
- **Errors** are RFC 9457 `application/problem+json` documents. Validation failures carry
  field-level `errors`.
- **Changes are live.** Workers pick up every definition change within their `poll_interval`.
  Only the affected pipeline's in-flight run is drained and resumed.

## Endpoints

| Method & path | Role | Purpose |
|---|---|---|
| `GET /auth/methods` | — | Enabled sign-in methods |
| `POST /auth/login` | — | Local username/password → token (rate limited) |
| `GET /auth/me` | any | The caller's identity, roles and level |
| `GET, POST /local-users` | SUPER_ADMIN | List / create local accounts |
| `GET, PUT, DELETE /local-users/{id}` | SUPER_ADMIN | Read / update roles, profile, enabled / delete |
| `PUT /local-users/{id}/password` | self or SUPER_ADMIN | Change own password (returns a new token) or reset another's |
| `GET /connections` | READ_ONLY | Connections (database-managed, plus read-only ones from the worker file) |
| `POST /connections` | ADMIN | Create |
| `POST /connections/test` | ADMIN | Test unsaved settings |
| `GET, PUT, DELETE /connections/{name}` | READ_ONLY / ADMIN | Read / replace / delete (refused while pipelines use it) |
| `POST /connections/{name}/test` | ADMIN | DB ping + `SELECT 1`, or one `GET` of `base_url` |
| `GET /secrets`, `GET /secrets/{name}` | READ_ONLY | Named secrets: metadata, reference and users (never the value) |
| `POST /secrets`, `PUT/DELETE /secrets/{name}` | ADMIN | Create / rotate or re-describe / delete (refused while referenced) |
| `GET /pipelines` | READ_ONLY | Pipelines with last run, lease holder, next run, 24h stats |
| `POST /pipelines` | ADMIN | Create (deep-validated) |
| `POST /pipelines/validate` | READ_ONLY | Validate without saving (always `200`) |
| `POST /pipelines/preview` | ADMIN | First batch through the transforms; writes nothing |
| `GET, PUT, DELETE /pipelines/{id}` | READ_ONLY / ADMIN | Read / replace / delete the definition (history and checkpoint are kept) |
| `POST /pipelines/{id}/enable`, `/disable` | OPERATOR | Toggle scheduling |
| `POST /pipelines/{id}/runs` | OPERATOR | Run now (`202` + a run request to follow) |
| `GET /run-requests/{id}` | READ_ONLY | Run-now status: `pending` → `claimed` → `done` (with `runKey`) |
| `GET, DELETE /pipelines/{id}/checkpoint` | READ_ONLY / ADMIN | Source position / reset it (full reload next run) |
| `GET /runs` | READ_ONLY | Runs, filterable by `pipeline`, `status`, `from`, `to`; paged |
| `GET /runs/{runKey}` | READ_ONLY | One run |
| `GET /dashboard` | READ_ONLY | Health overview |
| `GET /instances` | READ_ONLY | Worker heartbeats (stale after 60s) |
| `GET /system/info` | READ_ONLY | Versions, store, definitions revision, auth, encryption status |
| `GET /audit` | ADMIN | Audit log, paged and filterable |
| `GET /export` | ADMIN | Definitions as YAML (no secrets) |
| `POST /import` | ADMIN | Upsert YAML definitions; `?dryRun=true`; all-or-nothing |

## Examples

```bash
API=http://localhost:8090/api/v1
TOKEN=$(curl -s -XPOST $API/auth/login -d '{"username":"ops","password":"…"}' | jq -r .accessToken)
auth=(-H "Authorization: Bearer $TOKEN")

# An HTTP connection (the token is stored encrypted and never returned)
curl -s "${auth[@]}" -XPOST $API/connections -d '{
  "name": "catalog",
  "config": { "type": "http", "base_url": "https://api.example.com/v2",
              "auth": { "type": "bearer", "token": "s3cr3t" }, "rate_limit": { "qps": 5 } } }'

# A pipeline, validated against the real adapters first
curl -s "${auth[@]}" -XPOST $API/pipelines -d '{
  "id": "products", "description": "Catalogue to warehouse",
  "spec": {
    "schedule": { "interval": "15m" },
    "source": { "type": "rest", "connection": "catalog", "path": "/products", "records_path": "data" },
    "destination": { "type": "rdbms", "connection": "warehouse", "table": "products",
                     "columns": { "sku": "sku", "price": "price" }, "conflict_keys": ["sku"] } } }'

# Run it now and follow the request
REQ=$(curl -s "${auth[@]}" -XPOST $API/pipelines/products/runs | jq -r .id)
curl -s "${auth[@]}" $API/run-requests/$REQ

# Edit safely: read the version, send it back
V=$(curl -sI "${auth[@]}" $API/pipelines/products | grep -i etag | tr -d '\r' | cut -d' ' -f2)
curl -s "${auth[@]}" -XPOST $API/pipelines/products/disable -H "If-Match: $V"

# Definitions as code
curl -s "${auth[@]}" $API/export > definitions.yaml
curl -s "${auth[@]}" -XPOST "$API/import?dryRun=true" -H 'Content-Type: application/yaml' --data-binary @definitions.yaml
```

## Problem types

Every error response's `type` links to one of these sections.

### validation
`422`. The request or the definition is invalid. `errors` lists the problems; `field` is a dotted
path such as `batch.size` or `spec`. For pipelines, `spec` problems come from building the pipeline
with the real adapters and connections (unknown connection, bad column mapping, ...).

### not-found
`404`. The connection, pipeline, run, user or checkpoint does not exist.

### version-conflict
`409`. The `If-Match` version is stale: someone changed the definition since you read it. Fetch it
again, re-apply your change, and retry.

### exists
`409`. A connection, pipeline or username with that name already exists.

### conflict
`409`. The operation conflicts with current state. Examples: deleting a connection that pipelines
still use, resetting the checkpoint of a pipeline that is running, or removing or demoting the last
enabled SUPER_ADMIN.

### pipeline-disabled
`409`. "Run now" on a disabled pipeline. No worker loads disabled pipelines; enable it first.

### preview-failed
`422`. The preview could not read the source or run the transforms. `detail` carries the
adapter's error, e.g. connection refused, HTTP 401 or a missing table.

### encryption-key-missing
`503`. The admin API has no `ETL_CRYPTO_KEY`, so secrets can be neither stored nor read.
Connections without secrets still work.

### unauthenticated
`401`. Missing, malformed, expired or foreign token. Sign in again.

### session-revoked
`401`. A local token is valid but the account changed since it was issued: password changed or
reset, roles changed, disabled, or deleted. Sign in again.

### password-change-required
`403`. The account must replace its password first. Until then the token can only call
`PUT /local-users/{own id}/password` (and `GET /auth/me`).

### forbidden
`403`. Your roles do not allow the action, or the account has no Easy ETL role at all.

### invalid-credentials
`401` from `POST /auth/login`. The message is identical whether the account is missing, disabled
or the password is wrong, so the endpoint cannot be used to find usernames.

### rate-limited
`429` from `POST /auth/login` after repeated attempts for the same username and client. Wait for
`Retry-After` seconds.

### timeout
`504`. The operation exceeded its time budget (e.g. a slow source during preview).

### internal
`500`. An unexpected server error. `detail` carries a reference that matches the `request_id` in
the admin API's logs.
