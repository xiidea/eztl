import { describe, expect, it } from 'vitest';
import { Pipeline } from '../../core/api/models';
import {
  Doc,
  clean,
  docOf,
  fromYaml,
  mapOf,
  newDoc,
  requestOf,
  rowsOf,
  scalar,
  toMultiTable,
  toSingleTable,
  splitList,
  toYaml,
} from './pipeline-model';

describe('pipeline model', () => {
  it('cleans empty values but keeps zero and false', () => {
    expect(
      clean({ a: '', b: null, c: [], d: {}, e: 0, f: false, g: { h: '' }, i: ['x', ''] }),
    ).toEqual({
      e: 0,
      f: false,
      i: ['x'],
    });
  });

  it('builds the request body without losing unknown keys', () => {
    const doc: Doc = { ...newDoc(), id: 'orders', description: 'Orders', custom_key: 42 };
    doc['source'] = { ...doc['source'], connection: 'app', table: 'orders', exotic_option: 'kept' };
    const body = requestOf(doc);
    expect(body.id).toBe('orders');
    expect(body.enabled).toBe(true);
    expect(body.spec['custom_key']).toBe(42);
    expect(body.spec['source']['exotic_option']).toBe('kept');
    expect(body.spec['id']).toBeUndefined();
    expect(body.spec['transforms']).toBeUndefined();
    // An empty column mapping stays so the server can report it.
    expect(body.spec['destination']['columns']).toEqual({});
  });

  it('round-trips through YAML', () => {
    const doc = { ...newDoc(), id: 'x', schedule: { cron: '*/5 * * * *', timezone: 'UTC' } };
    const back = fromYaml(toYaml(doc));
    expect(back['schedule']).toEqual({ cron: '*/5 * * * *', timezone: 'UTC' });
    expect(back['id']).toBe('x');
    expect(() => fromYaml('- just\n- a list')).toThrow();
  });

  it('turns a stored pipeline into an editable document', () => {
    const p = {
      id: 'a',
      description: 'd',
      enabled: false,
      version: 3,
      spec: { schedule: { interval: '1m0s' } },
    } as unknown as Pipeline;
    const doc = docOf(p);
    expect(doc).toEqual({
      id: 'a',
      description: 'd',
      enabled: false,
      schedule: { interval: '1m0s' },
    });
    doc['schedule'].interval = '2m';
    expect(p.spec['schedule'].interval).toBe('1m0s'); // a copy, not the API object
  });

  it('maps rows and scalars like YAML', () => {
    expect(mapOf(rowsOf({ a: 'x', b: 'y' }))).toEqual({ a: 'x', b: 'y' });
    expect(
      mapOf([
        { key: ' ', value: 'drop' },
        { key: 'k', value: 'v' },
      ]),
    ).toEqual({ k: 'v' });
    expect(scalar('10')).toBe(10);
    expect(scalar('true')).toBe(true);
    expect(scalar('paid')).toBe('paid');
    expect(splitList(' a, b ,,c ')).toEqual(['a', 'b', 'c']);
  });
});

describe('multi-table destinations', () => {
  it('moves the single table into tables[0] and back, keeping shared settings', () => {
    const d: Doc = {
      type: 'rdbms',
      connection: 'dw',
      chunk_size: 200,
      table: 'user_entity',
      columns: { username: 'username' },
      conflict_keys: ['username'],
      version_column: 'v',
    };
    toMultiTable(d);
    expect(d).toEqual({
      type: 'rdbms',
      connection: 'dw',
      chunk_size: 200,
      tables: [
        {
          table: 'user_entity',
          columns: { username: 'username' },
          conflict_keys: ['username'],
          version_column: 'v',
        },
      ],
    });
    d['tables'].push({ table: 'user_attribute', attributes: { fields: { dept: 'department' } } });
    toSingleTable(d);
    expect(d['tables']).toBeUndefined();
    expect(d['table']).toBe('user_entity');
    expect(d['chunk_size']).toBe(200);
  });
});
