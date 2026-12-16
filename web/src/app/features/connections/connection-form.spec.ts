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
