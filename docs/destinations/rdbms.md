# RDBMS destination (`type: rdbms`)

Writes records to PostgreSQL or SQLite tables with chunked multi-row
`INSERT` / `INSERT … ON CONFLICT` statements. Each batch is one transaction.

- [Options reference](#options-reference)
- [Write modes and replays](#write-modes-and-replays)
- [Static values](#static-values)
- [Several tables in one transaction](#several-tables-in-one-transaction)
- [Key/value attribute tables](#keyvalue-attribute-tables)
- [Limitations](#limitations)

## Options reference

Shared by all tables:

| Option | Type | Default | Description |
|---|---|---|---|
| `connection` | string | **required** | A writable SQL connection (read-only connections are refused). |
| `chunk_size` | int | `500` | Rows per statement (capped by the driver's parameter limit). |
| `statement_timeout` | duration | `60s` | Timeout for the whole batch transaction. |
| `rate_limit.qps` / `.burst` | float / int | unlimited | Max transactions per second. |
| `tables` | list | — | Write to several tables; each entry takes the per-table options below. Mutually exclusive with the per-table options at the top level. |

Per table (at the top level for one table, or in each `tables` entry):

| Option | Type | Default | Description |
|---|---|---|---|
| `table` | identifier | **required** | `table` or `schema.table`. The table must exist. |
| `columns` | map | **required** | `destination column: record field`. Missing fields load `NULL`. |
| `values` | map | — | `destination column: static value` written on every row, e.g. a tenant id. See [static values](#static-values). |
| `mode` | `upsert` \| `insert_ignore` \| `insert` | `upsert` | See [write modes](#write-modes-and-replays). |
| `conflict_keys` | list | required for `upsert` / `insert_ignore` | Destination columns backed by a UNIQUE or PRIMARY KEY constraint. |
| `update_columns` | list | all mapped non-key columns | Columns an upsert overwrites. |
| `version_column` | column | — | Upserts only overwrite rows whose version is **less than or equal to** the incoming one. |
| `run_key_column` | column | — | Stores the run key for lineage. |
| `attributes` | object | — | Write one row per attribute instead of one row per record. See [attribute tables](#keyvalue-attribute-tables). |

## Write modes and replays

A batch can be written twice: after a crash between the write and its
checkpoint, or by a pod that paused right after losing its lease. Writes must
therefore be idempotent.

- **`upsert`** (recommended): `ON CONFLICT (conflict_keys) DO UPDATE`. Replays
  are harmless. With `version_column`, an older or replayed row never
  overwrites a newer one, which also makes `load_workers > 1` safe.
- **`insert_ignore`**: `ON CONFLICT DO NOTHING`. For append-only data.
- **`insert`**: plain insert. A replay duplicates rows or fails on a constraint.

Within one batch, rows with the same conflict key are collapsed and the last
occurrence wins (PostgreSQL refuses to update the same row twice in one statement).

## Static values

`values` writes the same value into a column on every row, for data the source
doesn't carry:

```yaml
destination:
  type: rdbms
  connection: warehouse
  table: identity.user_entity
  columns: { id: id, username: username }
  values:
    user_type: STUDENT
    tenant_id: MyTenantId
  conflict_keys: [id, tenant_id]
```

- A value is a single string, number, boolean or `null`, not a map or list.
  The database converts it to the column type, so `priority: "3"` fills an
  integer column.
- A column is either mapped in `columns` or set in `values`, not both.
- Static columns can be conflict keys. In the example, the same source `id`
  loaded for two tenants (two pipelines, each with its own `tenant_id`) gives
  two rows instead of one overwriting the other.
- For a value that differs per environment, use `${VAR}` in a YAML config file.
  Definitions stored in the database hold the literal value.

## Several tables in one transaction

`tables` writes every batch to each listed table, **in order, in one
transaction**. Either all tables see the batch or none do, so a checkpoint is
never ahead of any of them. Listing a parent table first satisfies foreign keys
from the tables after it.

```yaml
destination:
  type: rdbms
  connection: warehouse
  tables:
    - table: identity.user_entity
      columns: { username: username, email: email }
      conflict_keys: [username]
    - table: identity.user_profile
      columns: { username: username, bio: bio }
      conflict_keys: [username]
```

Each table has its own columns, keys, version column and mode. Rows are
collected for all tables before the transaction starts, so a bad record fails
the batch before anything is written.

## Key/value attribute tables

An attribute table stores one row per entity and attribute, like Keycloak's
`USER_ATTRIBUTE`, instead of one column per attribute. Different sources can
then contribute different attributes without changing the table.

Combined with `tables`, one source row fills a fixed entity table and its
attribute table:

```sql
CREATE TABLE identity.user_entity (
  id                bigint NOT NULL,
  tenant_id         text   NOT NULL,
  username          text,
  email             text,
  first_name        text,
  last_name         text,
  user_type         text,
  source_updated_at timestamptz,
  PRIMARY KEY (id, tenant_id)
);

CREATE TABLE identity.user_attribute (
  user_id           bigint NOT NULL,
  tenant_id         text   NOT NULL,
  name              text   NOT NULL,
  value             text,
  source_updated_at timestamptz,
  PRIMARY KEY (user_id, tenant_id, name),
  FOREIGN KEY (user_id, tenant_id) REFERENCES identity.user_entity (id, tenant_id)
);
```

```yaml
destination:
  type: rdbms
  connection: warehouse
  tables:
    - table: identity.user_entity
      columns:
        id: id
        username: username
        email: email
        first_name: first_name
        last_name: last_name
        source_updated_at: updated_at
      values:                     # static, same on every row
        tenant_id: MyTenantId
        user_type: STUDENT
      conflict_keys: [id, tenant_id]
      version_column: source_updated_at

    - table: identity.user_attribute
      columns:                    # copied onto every attribute row
        user_id: id
        source_updated_at: updated_at
      values:
        tenant_id: MyTenantId
      attributes:
        fields:                   # attribute name: record field
          dept: department
          job_status: status
          emp_pin: pin
        # name_column: name       # defaults
        # value_column: value
        # nulls: keep
      conflict_keys: [user_id, tenant_id, name]
      version_column: source_updated_at
```

The entity key is composite, `(id, tenant_id)`: `id` comes from the record and
`tenant_id` is a static value. The attribute table repeats both columns, so its
foreign key and its conflict key `(user_id, tenant_id, name)` line up with the
entity table.

The source row `{id: 7, username: alice, …, department: Ops, status: active, pin: 1234}`
becomes one `user_entity` row (`7, MyTenantId, alice, …, STUDENT`) and three
`user_attribute` rows:

| user_id | tenant_id | name | value |
|---|---|---|---|
| 7 | MyTenantId | dept | Ops |
| 7 | MyTenantId | emp_pin | 1234 |
| 7 | MyTenantId | job_status | active |

`attributes` options:

| Option | Default | Description |
|---|---|---|
| `fields` | **required** | `attribute name: record field`, or a list of fields when the names are the same (`fields: [dept, job_status]`). |
| `name_column` | `name` | Column that receives the attribute name. Must be in `conflict_keys` (with `upsert` / `insert_ignore`). |
| `value_column` | `value` | Column that receives the value, as text. |
| `nulls` | `keep` | `keep` writes a `NULL` value, so clearing a field in the source clears the attribute. `skip` writes no row, so the previous value stays. |

### Rules

- **Values are stored as text.** Strings stay unchanged. Numbers and booleans
  use their plain form (`1234`, `true`), times RFC 3339 in UTC, and objects or
  arrays JSON. Use a `text` value column. Cast in a view when reading
  (`value::int`).
- **Cleared values are `NULL` rows, not deletes.** With the default
  `nulls: keep`, readers should filter them out:
  ```sql
  CREATE VIEW identity.user_attribute_current AS
    SELECT * FROM identity.user_attribute WHERE value IS NOT NULL;
  ```
- **Removing an attribute from `fields` leaves its old rows.** The destination
  never deletes. Clean up once with
  `DELETE FROM identity.user_attribute WHERE name = 'old_attr'`.
- **One value per attribute.** The conflict key `(entity, name)` keeps one row
  per attribute; multi-valued attributes aren't supported.
- **Use the same key in both tables.** The entity key may be composite and
  built from record fields and static `values` (here `id` + `tenant_id`). Ids
  generated by the destination (e.g. a `uuid DEFAULT gen_random_uuid()` primary
  key referenced by the attribute table) can't be looked up during the load.
- **Several sources, one attribute table.** Give each source its own pipeline
  listing its own `fields`. If two sources may send the same attribute name,
  either add a `source` column set by `values` (e.g. `values: { source: hr }`)
  and include it in `conflict_keys`, so each source keeps its own value, or let
  `version_column` keep the newest value.
- **Row count multiplies.** 1,000 records with 20 attributes write 20,000
  attribute rows per batch. Lower `batch.size` if transactions get long.
- **Incremental syncs need a moving key.** An attribute change is only picked
  up if it moves the source row's `updated_at`. See the
  [RDBMS source](../sources/rdbms.md#keyset-mode-incremental).

## Limitations

See [Destinations in LIMITATIONS.md](../LIMITATIONS.md#destinations).
