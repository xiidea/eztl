# REST source (`type: rest`)

Extracts JSON records from an HTTP API, page by page, with pagination, auth,
client-side rate limiting, `Retry-After`-aware retries and bounded reads.

Each page fetched becomes one **batch**, and the pipeline loads and checkpoints it
before the run moves on (subject to `batch.buffer` read-ahead). A slow
destination therefore slows down API calls instead of buffering responses in
memory.

- [Quick example](#quick-example)
- [HTTP connections](#http-connections)
- [Options reference](#options-reference)
- [Requests: URL, query, headers, body](#requests)
- [Authentication](#authentication)
- [Response handling](#response-handling)
- [Pagination](#pagination)
- [Rate limiting, retries and timeouts](#rate-limiting-retries-and-timeouts)
- [Checkpoints, resume and run semantics](#checkpoints-resume-and-run-semantics)
- [Recipes](#recipes)
- [Limitations](#limitations)
- [Troubleshooting](#troubleshooting)

## Quick example

```yaml
pipelines:
  - id: products
    schedule: { interval: 30m }
    batch: { size: 100 }              # also the default page_size
    retry: { max_attempts: 6, initial_backoff: 500ms, max_backoff: 30s, max_retry_after: 2m }
    source:
      type: rest
      url: "https://api.example.com/v2/products"
      query: { status: active }
      auth: { type: bearer, token: "${PRODUCTS_API_TOKEN}" }
      records_path: data.items
      pagination:
        type: cursor
        cursor_param: after
        cursor_path: meta.next_cursor
        size_param: limit
        page_size: 100
      rate_limit: { qps: 5, burst: 1 }
      timeout: 20s
      max_pages: 10000
    transforms:
      - type: select
        fields: [sku, name, price, updated_at]
      - type: cast
        fields:
          price: { type: float }
          updated_at: { type: time }
    destination:
      type: rdbms
      connection: warehouse
      table: analytics.products
      columns: { sku: sku, name: name, price: price, source_updated_at: updated_at }
      conflict_keys: [sku]
      version_column: source_updated_at
```

## HTTP connections

The recommended setup puts the API's base URL, credentials and limits in a named **`http`
connection**, created in the console, through the admin API, or under `connections:` in a config
file. Sources then reference the connection and give only a `path`:

```yaml
connections:
  catalog:
    type: http
    base_url: https://api.example.com/v2
    auth: { type: bearer, token: "${CATALOG_TOKEN}" }   # stored encrypted when managed via the API
    headers: { X-Client: eztl }                          # default headers (not secret)
    secret_headers: { X-Api-Key: "${CATALOG_KEY}" }      # encrypted, never returned
    secret_query: { sig: "${CATALOG_SIG}" }              # encrypted query parameters
    query: { tenant: acme }                              # default query parameters
    timeout: 20s
    rate_limit: { qps: 5, burst: 1 }                     # shared by every pipeline using it
    max_conns_per_host: 8
    tls: { ca_pem: "-----BEGIN CERTIFICATE-----..." }   # optional private CA

pipelines:
  - id: products
    source:
      type: rest
      connection: catalog
      path: /products?status=active   # joined to base_url; may carry its own query
      records_path: data.items
      pagination: { type: cursor, cursor_param: after, cursor_path: meta.next_cursor }
```

Why use a connection:

- **One shared rate limit.** Every pipeline using the connection draws from the same token
  bucket, so their combined calls respect the API's quota on each worker. A source can still set
  its own, stricter `rate_limit`.
- **Credentials in one place.** With database-managed definitions, the token, password or
  header value is encrypted at rest, never returned by the API, and rotated without touching
  pipelines.
- **Private CAs** through `tls.ca_pem`.

HTTP connections are always **read-only**: sources can use them, destinations can't.

The order of precedence for a request is: connection defaults, then source `headers`/`query`
(which override same-named entries), then pagination parameters. With a connection, `url` and
`auth` must not be set on the source.

Put API keys in `auth`, `secret_headers` or `secret_query`, never in `headers` or `query`: those
two are ordinary settings, stored and shown in plain text.

Inline sources (`url:` and `auth:` on the source itself, no connection) keep working in config
files. Database-managed pipelines (console/API) reject inline `auth`, because a pipeline spec is
readable by every role. Use a connection instead.

## Options reference

| Option | Type | Default | Description |
|---|---|---|---|
| `connection` | string | — | Name of an `http` connection (recommended). Mutually exclusive with `url`. |
| `path` | string | — | Path (and optional query) appended to the connection's `base_url`. Requires `connection`. |
| `url` | string | required without `connection` | Absolute `http://` or `https://` URL. It may include a query string; those parameters are kept. |
| `method` | `GET` \| `POST` | `GET` | Case-insensitive. |
| `query` | map | — | Extra query parameters, **set** on every request (they replace a same-named parameter already in `url`). |
| `headers` | map | — | Extra request headers. Can override the default `Accept`. |
| `body` | string | — | Static request body (typically with `POST`). It's the same for every page, and `Content-Type: application/json` is set when a body is present. |
| `auth.type` | `bearer` \| `basic` \| `header` | none | See [Authentication](#authentication). |
| `auth.token` | string | — | `bearer`: token. |
| `auth.username`, `auth.password` | string | — | `basic`: credentials. |
| `auth.header`, `auth.value` | string | — | `header`: arbitrary header name and value (e.g. `X-Api-Key`). |
| `records_path` | string | `""` (root) | Dot path to the array of records in the JSON response, e.g. `data.items`. |
| `pagination.type` | `none` \| `page` \| `offset` \| `cursor` | `none` | See [Pagination](#pagination). |
| `pagination.page_size` | int | pipeline `batch.size` | Records requested per page. **Must not exceed the API's maximum** ([why](#page-size-must-not-exceed-the-apis-maximum)). |
| `pagination.size_param` | string | — | Query parameter carrying `page_size` (e.g. `limit`, `per_page`). Omitted if empty. Not sent for `type: none`. |
| `pagination.page_param` | string | required for `page` | Query parameter carrying the page number. |
| `pagination.start_page` | int | `1` | First page number (use `0` for zero-based APIs). |
| `pagination.offset_param` | string | required for `offset` | Query parameter carrying the offset (starts at `0`). |
| `pagination.cursor_param` | string | required for `cursor` | Query parameter carrying the cursor. |
| `pagination.cursor_path` | string | required for `cursor` | Dot path to the next cursor in the response body. |
| `rate_limit.qps` | float | `0` (unlimited) | Max requests per second (token bucket). Fractions allowed, e.g. `0.5` = one request every 2 s. |
| `rate_limit.burst` | int | `ceil(qps)` | Bucket size. |
| `timeout` | duration | `30s` | Per-request timeout: connect, headers and body. |
| `max_pages` | int | `0` (unlimited) | Safety cap on pages fetched **per run** (see [limitations](#limitations)). |
| `max_response_bytes` | int | `33554432` (32 MiB) | Responses larger than this fail the run (permanent error). |

Unknown keys are rejected at startup, so typos fail fast. Any value can use
`${ENV_VAR}` or `${ENV_VAR:-default}`. Keep secrets in environment variables
(a K8s Secret), never in the YAML file itself.

## Requests

For every page the source builds:

```
<method> <url>?<url's own params>&<query>&<size_param>=<page_size>&<pagination param>
Accept: application/json            (overridable via headers)
Content-Type: application/json      (only when body is set)
<headers...>
<auth header>                       (applied last; wins over a same-named entry in headers)
```

Notes:
- All query parameters are URL-encoded, and their order is not significant.
- Pagination parameters are always taken from the source's current position.
  They override any same-named parameter in `url` or `query`.
- The body is sent unchanged with every page; it is not templated (see [limitations](#limitations)).

## Authentication

```yaml
auth: { type: bearer, token: "${API_TOKEN}" }                     # Authorization: Bearer <token>
auth: { type: basic, username: svc-etl, password: "${API_PASSWORD}" }
auth: { type: header, header: X-Api-Key, value: "${API_KEY}" }    # any header
```

If the API wants a key in the **query string** instead, use `query: { api_key: "${API_KEY}" }`.
Query strings are stripped from error messages and logs, so the key is not logged.

Credentials are static for the life of the process. OAuth2 flows that need
token refresh are not supported yet (see [limitations](#limitations)).

## Response handling

1. The status code is classified (see [retries](#rate-limiting-retries-and-timeouts)).
2. The body is read up to `max_response_bytes` and parsed as JSON. Invalid JSON is a permanent error.
3. `records_path` is resolved by walking object keys separated by `.`:

   | Response | `records_path` |
   |---|---|
   | `[{...}, {...}]` | `""` (default) |
   | `{"data": [{...}]}` | `data` |
   | `{"data": {"items": [{...}]}}` | `data.items` |

   - The path not existing → **permanent error** (usually a wrong path, or an error body returned with HTTP 200).
   - The value at the path is `null` → zero records (treated as the last page).
   - The value is not an array, or an element is not an object → permanent error.
4. Every element becomes a record. Each top-level key is a field available to transforms and destination `columns`.
5. Numbers: integers become `int64`, everything else `float64` (recursively in nested objects/arrays).
   Integers beyond int64 range lose precision. Send them as strings if they matter (e.g. 64-bit unsigned IDs).
6. Nested objects/arrays stay structured for transforms. The RDBMS destination stores them as **JSON text**.

## Pagination

Every strategy stops at the first page that returns **zero records**. They also stop on the conditions below.

### `none`
A single request per run, for endpoints that return everything at once.

### `page`: page number

```yaml
pagination: { type: page, page_param: page, size_param: per_page, page_size: 100, start_page: 1 }
```
Requests `?page=1&per_page=100`, then `page=2`, and so on.
**Stops** when a page returns fewer than `page_size` records.

### `offset`: offset/limit

```yaml
pagination: { type: offset, offset_param: offset, size_param: limit, page_size: 500 }
```
Requests `?offset=0&limit=500`, then `offset=500`, and so on. The offset advances by the number of records actually received.
**Stops** when a page returns fewer than `page_size` records.

### `cursor`: opaque continuation token

```yaml
pagination: { type: cursor, cursor_param: starting_after, cursor_path: meta.next, size_param: limit, page_size: 100 }
```
The first request has no cursor parameter. Each response's `cursor_path` value
(string or number) is sent as `cursor_param` on the next request.
**Stops** when the next cursor is missing, `null` or `""`, or a page is empty.

The cursor must be a **token**, not a full URL. Some APIs return a next-page URL
(`"next": "https://api.example.com/items?page=3"`) or use a `Link:` header; neither is supported yet.

### Page size must not exceed the API's maximum

`page` and `offset` treat a **short page as the last page**. If you request
`page_size: 500` and the API silently caps pages at 100, the first page has 100
records. That's "short", so the run ends successfully after one page and the
rest of the data is never fetched. Always set `page_size` to a value the API
honours. `cursor` pagination isn't affected.

### Choosing a strategy

| API offers | Use | Notes |
|---|---|---|
| Cursor / continuation token | `cursor` | Most robust: stable under concurrent inserts and deletes |
| Page number | `page` | Pages can shift if data changes mid-run (see below) |
| Offset/limit | `offset` | Same drift caveat as `page` |
| Nothing (small dataset) | `none` | Mind `max_response_bytes` |

**Drift**: with `page`/`offset`, records inserted or deleted upstream during a
run shift later pages. A shifted record can be fetched twice, which is harmless
because the destination upserts. It can also be skipped for that run; the next
run catches it, since every run is a full pass (see below).

## Rate limiting, retries and timeouts

**Client-side rate limit.** `rate_limit` is a token bucket applied before every
request. Only one replica runs a given pipeline at a time (because of the pipeline lease), so the
limit is effectively **global** for the pipeline, however many pods are
running. Pipelines that share an [HTTP connection](#http-connections) also share its bucket. Inline
sources each have their own, so their limits add up: divide the API quota among them, or move them
onto a shared connection.

**Retries** use the pipeline's `retry` policy (exponential backoff with full jitter):

| Outcome | Classification | Behaviour |
|---|---|---|
| `2xx` | success | — |
| `429`, `408`, `500`, `502`, `503`, `504` | transient | Retried. `Retry-After` (seconds or HTTP date) is honoured, capped by `retry.max_retry_after`. |
| network error, timeout, connection reset | transient | Retried |
| other `4xx` (`400`, `401`, `403`, `404`, …), other `5xx` | permanent | Run fails immediately. Up to 512 bytes of the response body go into the error. |
| invalid JSON, wrong `records_path`, oversized body | permanent | Run fails immediately |

A failed request never advances the position, so a retry re-fetches the same
page. When retries run out, the run is marked `failed` and is retried as a whole
after `run_retry_delay` (doubling each time), up to `max_attempts` per slot.

**Timeouts.** `timeout` bounds each request, and the pipeline's `run_timeout` bounds the whole run.

**Connection limits.** All REST sources share one HTTP transport, capped at 16
concurrent connections and 8 idle connections per host. Proxies are honoured via
`HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY`.

## Checkpoints, resume and run semantics

- The checkpoint is the **next page to fetch**, e.g. `{"page":7,"pages":6}`,
  `{"offset":3000}` or `{"cursor":"abc"}`.
  It is saved once a page has been **loaded** into the destination.
- The REST cursor only applies to the run that saved it. If a pod crashes or is drained mid-run,
  the replica that takes over the **same run** resumes from the next page. A
  **new** scheduled run starts again from the first page.
- So every run is a **full pass** over the endpoint, and destination upserts on
  `conflict_keys` keep repeated passes idempotent. Use `version_column` (e.g. the
  record's `updated_at`) so an older copy never overwrites a newer one.
- Records that disappear from the API are **not deleted** from the destination.
  If the API exposes a status or deleted flag, load it and filter in a view.

## Recipes

**GitHub-style page pagination**
```yaml
url: https://api.github.com/orgs/xiidea/repos
headers: { X-GitHub-Api-Version: "2022-11-28" }
auth: { type: bearer, token: "${GITHUB_TOKEN}" }
pagination: { type: page, page_param: page, size_param: per_page, page_size: 100 }
rate_limit: { qps: 1 }
```

**Stripe-style cursor, where the cursor is the last record's id**

The cursor must be at a fixed path in the response body. APIs that expect
"id of the last item" (`starting_after=<last id>`) instead of a returned token
aren't supported yet.

**Search API with a POST body**
```yaml
method: POST
url: https://api.example.com/search
body: '{"filter":{"status":"active"}}'
records_path: hits
pagination: { type: offset, offset_param: from, size_param: size, page_size: 200 }
```

**Slow, strictly limited API (e.g. 30 requests/minute)**
```yaml
rate_limit: { qps: 0.5, burst: 1 }
timeout: 60s
```
Also set the pipeline `retry.max_retry_after` to at least the API's longest `Retry-After`.

## Limitations

These are current, known gaps. Most are small additions to `internal/adapters/source/restsource`:

| Limitation | Impact | Workaround |
|---|---|---|
| **No incremental extraction**: the cursor only applies within a run, and request parameters can't use the last checkpoint (no `updated_since={{last}}`) | Every run re-reads the full endpoint | Schedule according to API cost; rely on upserts + `version_column`; use `max_pages` as a guard |
| **No deletes**: records removed upstream stay in the destination | Stale rows | Load a status/deleted flag if the API offers one; otherwise reconcile out of band |
| **Short page = last page** for `page`/`offset` | Truncated runs if `page_size` exceeds the API maximum | Set `page_size` ≤ the API maximum |
| **`max_pages` ends the run as `succeeded`** | Silent truncation when the cap is hit | Set it well above the expected page count; watch `etl_records_extracted_total` |
| No `Link` header / next-URL pagination | APIs like GitHub's `Link: rel="next"` or `"next": "https://..."` | Use `page`/`offset` if the API also supports them |
| No "last record id" cursor (`starting_after=<last id>`) | Stripe-like APIs | Use another strategy if available |
| Static request body (not templated per page) | Body-based pagination (e.g. GraphQL `after`, Elasticsearch `search_after`) unsupported | — |
| `records_path` is dot-separated object keys only: no array indexing, no keys containing `.` | Unusual response shapes | — |
| JSON only | XML/CSV/NDJSON APIs unsupported | — |
| Static credentials; no OAuth2 client-credentials / refresh flow | Short-lived tokens expire mid-life of the pod | Use a long-lived token, or restart pods on rotation |
| No mTLS client certificates | APIs requiring client certificates | Private CAs are supported via the connection's `tls.ca_pem` |
| Retryable status set is fixed | Some APIs signal transient errors with other codes | — |
| Error messages include up to 512 bytes of the error response body | Could expose data in logs if an API echoes sensitive content | — |
| Integers beyond int64 lose precision | Large unsigned IDs | Ask the API for string IDs |

See also the [engine-wide limitations](../LIMITATIONS.md).

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `records_path "x" not found in response` | Wrong path, or the API returned an error JSON with HTTP 200. Inspect the raw response with `curl`. |
| Run succeeds but only one page loaded | `page_size` is larger than the API's maximum, or `max_pages` was hit |
| `response exceeds max_response_bytes` | Lower `page_size` or raise `max_response_bytes` |
| Runs slow down sharply | `Retry-After` responses being honoured; check the logs for `transient error, retrying` with `wait=` |
| `HTTP 401/403` fails immediately | Credentials or scopes; these are not retried by design |
| Pod memory grows with large pages | Peak memory ≈ `(batch.buffer + transform_workers + 2·load_workers + 2) × page_size` records, plus one raw response body |
