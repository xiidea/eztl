import { describe, expect, it } from 'vitest';
import { Connection } from '../../core/api/models';
import { emptyModel, fromConnection, toConfig } from './connection-form';

describe('connection form mapping', () => {
  it('sends read_only for database connections only when set', () => {
    expect(toConfig({ ...emptyModel(), type: 'postgres', readOnly: true })['read_only']).toBe(true);
    expect(toConfig({ ...emptyModel(), type: 'postgres' })['read_only']).toBeUndefined();
    // HTTP connections are always read-only server-side; the flag is never sent.
    expect(
      toConfig({ ...emptyModel(), type: 'http', readOnly: true })['read_only'],
    ).toBeUndefined();
  });

  it('reads the flag back from a stored connection', () => {
    const c = {
      name: 'src',
      type: 'postgres',
      config: { type: 'postgres', read_only: true },
      secrets: {},
    } as unknown as Connection;
    expect(fromConnection(c).readOnly).toBe(true);
  });

  it('never puts secrets into the config unless typed', () => {
    const cfg = toConfig({
      ...emptyModel(),
      type: 'http',
      baseUrl: 'https://x',
      authType: 'bearer',
    });
    expect(cfg['auth']).toEqual({ type: 'bearer' }); // blank token = keep the stored one
  });
});

describe('secret headers and query', () => {
  it('sends only typed values; stored entries left blank are kept server-side', () => {
    const cfg = toConfig({
      ...emptyModel(),
      type: 'http',
      baseUrl: 'https://x',
      secretHeaders: [
        { key: 'X-Api-Key', value: 'new-value', stored: false },
        { key: 'X-Old', value: '', stored: true },
      ],
      secretQuery: [{ key: 'sig', value: '', stored: true }],
    });
    expect(cfg['secret_headers']).toEqual({ 'X-Api-Key': 'new-value' });
    expect(cfg['secret_query']).toBeUndefined();
  });

  it('lists stored entries by name only', () => {
    const c = {
      name: 'api',
      type: 'http',
      config: { type: 'http' },
      secrets: { 'secret_headers.X-Api-Key': true, 'secret_query.sig': true, 'auth.token': true },
    } as unknown as Connection;
    const m = fromConnection(c);
    expect(m.secretHeaders).toEqual([{ key: 'X-Api-Key', value: '', stored: true }]);
    expect(m.secretQuery).toEqual([{ key: 'sig', value: '', stored: true }]);
  });
});
