/* eslint-disable @typescript-eslint/no-explicit-any */
import { parse, stringify } from 'yaml';
import { Pipeline } from '../../core/api/models';

/**
 * The editor works on one plain document in the same shape as a pipeline in a YAML config file
 * (id, description, enabled + spec). Structured forms edit it in place, the YAML tab is just
 * stringify/parse of it, and unknown keys survive both — nothing the form doesn't understand is
 * ever dropped.
 */
export type Doc = Record<string, any>;

export const SOURCE_TYPES = ['rdbms', 'rest'] as const;
export const TRANSFORM_TYPES = ['select', 'rename', 'filter', 'cast', 'mask'] as const;
export const FILTER_OPS = [
  'eq',
  'ne',
  'gt',
  'gte',
  'lt',
  'lte',
  'in',
  'not_in',
  'exists',
  'not_exists',
  'is_null',
  'not_null',
  'contains',
  'prefix',
  'suffix',
  'regex',
] as const;
export const CAST_TYPES = ['string', 'int', 'float', 'bool', 'time'] as const;

export function newDoc(): Doc {
  return {
    id: '',
    description: '',
    enabled: true,
    schedule: { interval: '5m' },
    source: newSource('rdbms'),
    transforms: [],
    destination: {
      type: 'rdbms',
      connection: '',
      table: '',
      mode: 'upsert',
      columns: {},
      conflict_keys: [],
    },
  };
}

export function newSource(type: string): Doc {
  return type === 'rest'
    ? { type: 'rest', connection: '', path: '/', records_path: '', pagination: { type: 'none' } }
    : { type: 'rdbms', connection: '', table: '', mode: 'keyset', key_columns: ['id'] };
}

export function newTransform(type: string): Doc {
  switch (type) {
    case 'select':
      return { type, fields: [] };
    case 'rename':
      return { type, mapping: {} };
    case 'filter':
      return { type, mode: 'all', action: 'keep', rules: [{ field: '', op: 'eq', value: '' }] };
    case 'cast':
      return { type, on_error: 'fail', fields: {} };
    default:
      return { type: 'mask', fields: [], strategy: 'redact' };
  }
}

/** The editable document of a stored pipeline. */
export function docOf(p: Pipeline): Doc {
  return structuredClone({ id: p.id, description: p.description, enabled: p.enabled, ...p.spec });
}

/** Removes empty strings, nulls, empty arrays and empty objects (server defaults then apply). */
export function clean(v: any): any {
  if (Array.isArray(v)) {
    return v.map(clean).filter((x) => !isEmpty(x));
  }
  if (v && typeof v === 'object') {
    const out: Doc = {};
    for (const [k, val] of Object.entries(v)) {
      const c = clean(val);
      if (!isEmpty(c)) out[k] = c;
    }
    return out;
  }
  return v;
}

function isEmpty(v: any): boolean {
  return (
    v === '' ||
    v === null ||
    v === undefined ||
    (Array.isArray(v) && v.length === 0) ||
    (typeof v === 'object' && !Array.isArray(v) && Object.keys(v).length === 0)
  );
}

/** Splits the document into the API request body. */
export function requestOf(doc: Doc): {
  id: string;
  description: string;
  enabled: boolean;
  spec: Doc;
} {
  const { id, description, enabled, ...spec } = clean(structuredClone(doc));
  // Required-but-possibly-empty shapes must survive cleaning so the server reports them precisely.
  if (doc['destination']?.columns && !spec.destination?.columns) {
    spec.destination = { ...(spec.destination ?? {}), columns: {} };
  }
  return { id: id ?? '', description: description ?? '', enabled: enabled !== false, spec };
}

export function toYaml(doc: Doc): string {
  return stringify(clean(structuredClone(doc)));
}

/** Parses the YAML tab back into a document; throws with a readable message on bad input. */
export function fromYaml(text: string): Doc {
  const value = parse(text);
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new Error('The definition must be a YAML mapping (key: value).');
  }
  return value as Doc;
}

/** Map editor helpers: objects edited as ordered rows. */
export interface Row {
  key: string;
  value: string;
}

export function rowsOf(m: Record<string, unknown> | undefined): Row[] {
  return Object.entries(m ?? {}).map(([key, value]) => ({ key, value: String(value ?? '') }));
}

export function mapOf(rows: Row[]): Record<string, string> {
  return Object.fromEntries(rows.filter((r) => r.key.trim()).map((r) => [r.key.trim(), r.value]));
}

/** Parses a scalar the way YAML would ("10" -> 10, "true" -> true, "abc" -> "abc"). */
export function scalar(text: string): unknown {
  const t = text.trim();
  if (t === '') return '';
  try {
    const v = parse(t);
    return typeof v === 'object' && v !== null ? t : v;
  } catch {
    return t;
  }
}

export function list(value: unknown): string {
  return Array.isArray(value) ? value.join(', ') : '';
}

export function splitList(text: string): string[] {
  return text
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/** Per-table keys of an rdbms destination; everything else is shared by all tables. */
const TABLE_KEYS = [
  'table',
  'columns',
  'values',
  'mode',
  'conflict_keys',
  'update_columns',
  'version_column',
  'run_key_column',
  'attributes',
];

/** Moves a single-table destination into `tables[0]` (in place). */
export function toMultiTable(d: Doc): void {
  if (Array.isArray(d['tables'])) return;
  const first: Doc = {};
  for (const k of TABLE_KEYS) {
    if (k in d) first[k] = d[k];
    delete d[k];
  }
  d['tables'] = [first];
}

/** Makes `tables[0]` the single table (in place); further tables are dropped. */
export function toSingleTable(d: Doc): void {
  if (!Array.isArray(d['tables'])) return;
  Object.assign(d, d['tables'][0] ?? {});
  delete d['tables'];
}
