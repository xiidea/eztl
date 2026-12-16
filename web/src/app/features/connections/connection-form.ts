import { NgTemplateOutlet } from '@angular/common';
import {
  ChangeDetectorRef,
  Component,
  OnInit,
  computed,
  inject,
  input,
  signal,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { Connection, ConnectionType, SecretPath, TestResult } from '../../core/api/models';
import { Notifications } from '../../shared/notifications';

interface Pair {
  key: string;
  value: string;
}

/** A secret header/query entry; `stored` entries have a value on the server we never see. */
export interface SecretRow {
  key: string;
  value: string;
  stored: boolean;
}

function storedRows(c: Connection, prefix: string): SecretRow[] {
  return Object.keys(c.secrets ?? {})
    .filter((p) => p.startsWith(prefix))
    .sort()
    .map((p) => ({ key: p.slice(prefix.length), value: '', stored: true }));
}

/** The editable form state; mapped to/from the API's config document. */
export interface ConnectionModel {
  name: string;
  description: string;
  type: ConnectionType;
  dsn: string;
  maxOpenConns: number | null;
  maxIdleConns: number | null;
  connMaxLifetime: string;
  connMaxIdleTime: string;
  baseUrl: string;
  authType: '' | 'bearer' | 'basic' | 'header';
  token: string;
  username: string;
  password: string;
  header: string;
  headerValue: string;
  headers: Pair[];
  query: Pair[];
  secretHeaders: SecretRow[];
  secretQuery: SecretRow[];
  timeout: string;
  qps: number | null;
  burst: number | null;
  maxConnsPerHost: number | null;
  readOnly: boolean;
  caPem: string;
}

export function emptyModel(): ConnectionModel {
  return {
    name: '',
    description: '',
    type: 'postgres',
    dsn: '',
    maxOpenConns: null,
    maxIdleConns: null,
    connMaxLifetime: '',
    connMaxIdleTime: '',
    baseUrl: '',
    authType: '',
    token: '',
    username: '',
    password: '',
    header: '',
    headerValue: '',
    headers: [],
    query: [],
    secretHeaders: [],
    secretQuery: [],
    timeout: '',
    qps: null,
    burst: null,
    maxConnsPerHost: null,
    caPem: '',
    readOnly: false,
  };
}

/* eslint-disable @typescript-eslint/no-explicit-any */
export function fromConnection(c: Connection): ConnectionModel {
  const cfg = c.config as any;
  const pairs = (m?: Record<string, string>) =>
    Object.entries(m ?? {}).map(([key, value]) => ({ key, value }));
  return {
    ...emptyModel(),
    name: c.name,
    description: c.description,
    type: c.type,
    maxOpenConns: cfg.max_open_conns ?? null,
    maxIdleConns: cfg.max_idle_conns ?? null,
    connMaxLifetime: cfg.conn_max_lifetime ?? '',
    connMaxIdleTime: cfg.conn_max_idle_time ?? '',
    baseUrl: cfg.base_url ?? '',
    authType: cfg.auth?.type ?? '',
    username: cfg.auth?.username ?? '',
    header: cfg.auth?.header ?? '',
    headers: pairs(cfg.headers),
    query: pairs(cfg.query),
    secretHeaders: storedRows(c, 'secret_headers.'),
    secretQuery: storedRows(c, 'secret_query.'),
    timeout: cfg.timeout ?? '',
    qps: cfg.rate_limit?.qps ?? null,
    burst: cfg.rate_limit?.burst ?? null,
    maxConnsPerHost: cfg.max_conns_per_host ?? null,
    caPem: cfg.tls?.ca_pem ?? '',
    readOnly: cfg.read_only === true,
  };
}

/** Builds the API config document, omitting empty fields (server defaults apply). */
export function toConfig(m: ConnectionModel): Record<string, any> {
  const cfg: Record<string, any> = { type: m.type };
  // HTTP connections are always read-only; the flag only applies to databases.
  if (m.type !== 'http' && m.readOnly) cfg['read_only'] = true;
  const set = (k: string, v: unknown) => {
    if (v !== '' && v !== null && v !== undefined) cfg[k] = v;
  };
  if (m.type === 'http') {
    set('base_url', m.baseUrl.trim());
    set('timeout', m.timeout.trim());
    set('max_conns_per_host', m.maxConnsPerHost);
    const pairs = (ps: Pair[]) =>
      Object.fromEntries(ps.filter((p) => p.key.trim()).map((p) => [p.key.trim(), p.value]));
    if (m.headers.some((p) => p.key.trim())) cfg['headers'] = pairs(m.headers);
    if (m.query.some((p) => p.key.trim())) cfg['query'] = pairs(m.query);
    // Secret entries: only typed values are sent. A stored entry left blank is
    // kept by the server; removing one goes through clearSecrets.
    const typed = (rows: SecretRow[]) =>
      Object.fromEntries(
        rows.filter((r) => r.key.trim() && r.value).map((r) => [r.key.trim(), r.value]),
      );
    if (Object.keys(typed(m.secretHeaders)).length) cfg['secret_headers'] = typed(m.secretHeaders);
    if (Object.keys(typed(m.secretQuery)).length) cfg['secret_query'] = typed(m.secretQuery);
    if (m.qps) cfg['rate_limit'] = { qps: m.qps, ...(m.burst ? { burst: m.burst } : {}) };
    if (m.caPem.trim()) cfg['tls'] = { ca_pem: m.caPem };
    if (m.authType) {
      const auth: Record<string, string> = { type: m.authType };
      if (m.authType === 'bearer' && m.token) auth['token'] = m.token;
      if (m.authType === 'basic') {
        auth['username'] = m.username;
        if (m.password) auth['password'] = m.password;
      }
      if (m.authType === 'header') {
        auth['header'] = m.header;
        if (m.headerValue) auth['value'] = m.headerValue;
      }
      cfg['auth'] = auth;
    }
  } else {
    set('dsn', m.dsn);
    set('max_open_conns', m.maxOpenConns);
    set('max_idle_conns', m.maxIdleConns);
    set('conn_max_lifetime', m.connMaxLifetime.trim());
    set('conn_max_idle_time', m.connMaxIdleTime.trim());
  }
  return cfg;
}
/* eslint-enable @typescript-eslint/no-explicit-any */

@Component({
  selector: 'app-connection-form',
  imports: [FormsModule, RouterLink, NgTemplateOutlet],
  template: `
    <header class="mb-6">
      <a routerLink="/connections" class="text-[12.5px]">← Connections</a>
      <h1 class="mt-1">{{ editing() ? 'Edit ' + name() : 'New connection' }}</h1>
    </header>
    <form class="max-w-3xl space-y-6" (ngSubmit)="save()">
      <section class="card card-body grid gap-4 sm:grid-cols-2">
        <div>
          <label class="label" for="c-name">Name</label>
          <input
            class="input font-mono"
            id="c-name"
            name="name"
            [(ngModel)]="m.name"
            [disabled]="editing()"
            placeholder="crm-api"
            required
          />
          <p class="hint">
            Lowercase letters, digits, '-' and '_'. Pipelines refer to it by this name.
          </p>
        </div>
        <div>
          <label class="label" for="c-type">Type</label>
          <select class="input" id="c-type" name="type" [(ngModel)]="m.type" [disabled]="editing()">
            <option value="postgres">PostgreSQL</option>
            <option value="sqlite">SQLite</option>
            <option value="http">HTTP API</option>
          </select>
        </div>
        <div class="sm:col-span-2">
          <label class="label" for="c-desc">Description</label>
          <input class="input" id="c-desc" name="description" [(ngModel)]="m.description" />
        </div>
      </section>

      @if (m.type === 'http') {
        <section class="card card-body space-y-4">
          <h2>Endpoint</h2>
          <p class="hint !mt-0">
            HTTP connections are always read-only: they can be used by sources only.
          </p>
          <div>
            <label class="label" for="c-url">Base URL</label>
            <input
              class="input font-mono"
              id="c-url"
              name="baseUrl"
              [(ngModel)]="m.baseUrl"
              placeholder="https://api.example.com/v1"
            />
            <p class="hint">Sources append their own path, e.g. <code>/products</code>.</p>
          </div>
          <div class="grid gap-4 sm:grid-cols-4">
            <div>
              <label class="label" for="c-timeout">Timeout</label
              ><input
                class="input"
                id="c-timeout"
                name="timeout"
                [(ngModel)]="m.timeout"
                placeholder="30s"
              />
            </div>
            <div>
              <label class="label" for="c-qps">Rate limit (req/s)</label
              ><input
                class="input"
                id="c-qps"
                name="qps"
                type="number"
                step="0.1"
                min="0"
                [(ngModel)]="m.qps"
                placeholder="unlimited"
              />
            </div>
            <div>
              <label class="label" for="c-burst">Burst</label
              ><input
                class="input"
                id="c-burst"
                name="burst"
                type="number"
                min="0"
                [(ngModel)]="m.burst"
              />
            </div>
            <div>
              <label class="label" for="c-mcph">Max connections</label
              ><input
                class="input"
                id="c-mcph"
                name="mcph"
                type="number"
                min="0"
                [(ngModel)]="m.maxConnsPerHost"
                placeholder="16"
              />
            </div>
          </div>
          <p class="hint -mt-2">
            The rate limit is shared by every pipeline using this connection.
          </p>
        </section>
        <section class="card card-body space-y-4">
          <h2>Authentication</h2>
          <div class="grid gap-4 sm:grid-cols-3">
            <div>
              <label class="label" for="c-auth">Scheme</label>
              <select class="input" id="c-auth" name="authType" [(ngModel)]="m.authType">
                <option value="">None</option>
                <option value="bearer">Bearer token</option>
                <option value="basic">Basic (username/password)</option>
                <option value="header">Custom header (API key)</option>
              </select>
            </div>
            @if (m.authType === 'bearer') {
              <div class="sm:col-span-2">
                <label class="label" for="c-token">Token</label>
                <input
                  class="input"
                  id="c-token"
                  name="token"
                  type="password"
                  autocomplete="off"
                  [(ngModel)]="m.token"
                  [placeholder]="secretPlaceholder('auth.token')"
                />
                <ng-container *ngTemplateOutlet="clear; context: { path: 'auth.token' }" />
              </div>
            }
            @if (m.authType === 'basic') {
              <div>
                <label class="label" for="c-user">Username</label
                ><input
                  class="input"
                  id="c-user"
                  name="username"
                  autocomplete="off"
                  [(ngModel)]="m.username"
                />
              </div>
              <div>
                <label class="label" for="c-pass">Password</label>
                <input
                  class="input"
                  id="c-pass"
                  name="password"
                  type="password"
                  autocomplete="off"
                  [(ngModel)]="m.password"
                  [placeholder]="secretPlaceholder('auth.password')"
                />
              </div>
            }
            @if (m.authType === 'header') {
              <div>
                <label class="label" for="c-hname">Header</label
                ><input
                  class="input font-mono"
                  id="c-hname"
                  name="header"
                  [(ngModel)]="m.header"
                  placeholder="X-Api-Key"
                />
              </div>
              <div>
                <label class="label" for="c-hval">Value</label>
                <input
                  class="input"
                  id="c-hval"
                  name="headerValue"
                  type="password"
                  autocomplete="off"
                  [(ngModel)]="m.headerValue"
                  [placeholder]="secretPlaceholder('auth.value')"
                />
              </div>
            }
          </div>
        </section>
        <section class="card card-body space-y-4">
          <h2>Defaults sent with every request</h2>
          @for (group of pairGroups; track group.key) {
            <div>
              <p class="label">{{ group.label }}</p>
              @for (p of m[group.key]; track $index) {
                <div class="mb-2 flex gap-2">
                  <input
                    class="input font-mono"
                    [name]="group.key + 'k' + $index"
                    [(ngModel)]="p.key"
                    placeholder="name"
                  />
                  <input
                    class="input font-mono"
                    [name]="group.key + 'v' + $index"
                    [(ngModel)]="p.value"
                    placeholder="value"
                  />
                  <button class="btn btn-sm" type="button" (click)="m[group.key].splice($index, 1)">
                    Remove
                  </button>
                </div>
              }
              <button
                class="btn btn-sm"
                type="button"
                (click)="m[group.key].push({ key: '', value: '' })"
              >
                Add {{ group.single }}
              </button>
            </div>
          }
          @for (group of secretGroups; track group.key) {
            <div>
              <p class="label">{{ group.label }}</p>
              <p class="hint !mt-0 mb-2">
                Encrypted and never shown again. Use these for API keys passed as a
                {{ group.single }}.
              </p>
              @for (r of m[group.key]; track $index) {
                <div class="mb-2 flex items-center gap-2">
                  <input
                    class="input font-mono"
                    [name]="group.key + 'k' + $index"
                    [(ngModel)]="r.key"
                    [disabled]="r.stored"
                    placeholder="name"
                  />
                  <input
                    class="input font-mono"
                    type="password"
                    autocomplete="off"
                    [name]="group.key + 'v' + $index"
                    [(ngModel)]="r.value"
                    [placeholder]="r.stored ? '•••••••• stored — leave blank to keep' : 'value'"
                  />
                  <button
                    class="btn btn-sm"
                    type="button"
                    (click)="removeSecretRow(group.key, group.prefix, $index)"
                  >
                    Remove
                  </button>
                </div>
              }
              <button
                class="btn btn-sm"
                type="button"
                (click)="m[group.key].push({ key: '', value: '', stored: false })"
              >
                Add secret {{ group.single }}
              </button>
            </div>
          }
          <div>
            <label class="label" for="c-ca">Extra trusted CA (PEM)</label>
            <textarea
              class="input h-24 font-mono text-[12px]"
              id="c-ca"
              name="caPem"
              [(ngModel)]="m.caPem"
              placeholder="-----BEGIN CERTIFICATE-----"
            ></textarea>
            <p class="hint">Only needed for APIs behind a private certificate authority.</p>
          </div>
        </section>
      } @else {
        <section class="card card-body space-y-4">
          <h2>Database</h2>
          <label class="flex items-start gap-2">
            <input
              type="checkbox"
              class="mt-0.5 accent-accent"
              name="readOnly"
              [(ngModel)]="m.readOnly"
            />
            <span>
              <span class="font-medium">Read-only (source only)</span>
              <span class="hint block !mt-0">
                Pipelines may read from it but never write to it: destinations refuse it, and
                sessions are opened read-only so the database enforces it too.
              </span>
            </span>
          </label>
          <div>
            <label class="label" for="c-dsn">DSN</label>
            <input
              class="input font-mono"
              id="c-dsn"
              name="dsn"
              type="password"
              autocomplete="off"
              [(ngModel)]="m.dsn"
              [placeholder]="
                secretPlaceholder(
                  'dsn',
                  m.type === 'postgres'
                    ? 'postgres://user:pass@host:5432/db?sslmode=require'
                    : 'file:/data/app.db'
                )
              "
            />
            <ng-container *ngTemplateOutlet="clear; context: { path: 'dsn' }" />
            <p class="hint">Stored encrypted; never shown again.</p>
          </div>
          <div class="grid gap-4 sm:grid-cols-4">
            <div>
              <label class="label" for="c-open">Max open</label
              ><input
                class="input"
                id="c-open"
                name="maxOpen"
                type="number"
                min="1"
                [(ngModel)]="m.maxOpenConns"
                placeholder="10"
              />
            </div>
            <div>
              <label class="label" for="c-idle">Max idle</label
              ><input
                class="input"
                id="c-idle"
                name="maxIdle"
                type="number"
                min="0"
                [(ngModel)]="m.maxIdleConns"
                placeholder="5"
              />
            </div>
            <div>
              <label class="label" for="c-life">Max lifetime</label
              ><input
                class="input"
                id="c-life"
                name="life"
                [(ngModel)]="m.connMaxLifetime"
                placeholder="30m"
              />
            </div>
            <div>
              <label class="label" for="c-idlet">Max idle time</label
              ><input
                class="input"
                id="c-idlet"
                name="idlet"
                [(ngModel)]="m.connMaxIdleTime"
                placeholder="5m"
              />
            </div>
          </div>
        </section>
      }

      <ng-template #clear let-path="path">
        @if (stored()[path]) {
          <label class="mt-1 inline-flex items-center gap-1.5 text-[12.5px] text-ink-2">
            <input
              type="checkbox"
              [checked]="clearSecrets().includes(path)"
              (change)="toggleClear(path)"
            />
            Remove the stored value
          </label>
        }
      </ng-template>

      @if (testResult(); as r) {
        <div class="card px-5 py-3" [class.border-ok]="r.ok" [class.border-danger]="!r.ok">
          <strong [class.text-ok]="r.ok" [class.text-danger]="!r.ok">{{
            r.ok ? 'Reachable' : 'Not reachable'
          }}</strong>
          <span class="muted"> · {{ r.latencyMs }} ms</span>
          <p class="mt-1 font-mono text-[12.5px] text-ink-2">{{ r.detail }}</p>
        </div>
      }
      <div class="flex gap-2">
        <button class="btn btn-primary" type="submit" [disabled]="saving()">
          {{ saving() ? 'Saving…' : 'Save' }}
        </button>
        <button class="btn" type="button" [disabled]="testing()" (click)="test()">
          {{ testing() ? 'Testing…' : 'Test connection' }}
        </button>
        <a class="btn btn-ghost" routerLink="/connections">Cancel</a>
      </div>
    </form>
  `,
})
export class ConnectionForm implements OnInit {
  /** Route parameter (edit mode). */
  readonly name = input<string>();
  private readonly api = inject(ApiService);
  private readonly router = inject(Router);
  private readonly notifications = inject(Notifications);
  private readonly cdr = inject(ChangeDetectorRef);

  m: ConnectionModel = emptyModel();
  readonly editing = computed(() => !!this.name());
  readonly version = signal<number | undefined>(undefined);
  readonly stored = signal<Record<string, boolean | undefined>>({});
  readonly clearSecrets = signal<string[]>([]);
  readonly saving = signal(false);
  readonly testing = signal(false);
  readonly testResult = signal<TestResult | null>(null);
  readonly secretGroups = [
    {
      key: 'secretHeaders' as const,
      prefix: 'secret_headers.',
      label: 'Secret headers',
      single: 'header',
    },
    {
      key: 'secretQuery' as const,
      prefix: 'secret_query.',
      label: 'Secret query parameters',
      single: 'parameter',
    },
  ];

  /** Removing a stored entry clears it on the server; a new one is just dropped. */
  removeSecretRow(key: 'secretHeaders' | 'secretQuery', prefix: string, i: number): void {
    const [row] = this.m[key].splice(i, 1);
    if (row?.stored && !this.clearSecrets().includes(prefix + row.key)) {
      this.clearSecrets.update((all) => [...all, prefix + row.key]);
    }
  }

  readonly pairGroups = [
    { key: 'headers' as const, label: 'Headers', single: 'header' },
    { key: 'query' as const, label: 'Query parameters', single: 'parameter' },
  ];

  ngOnInit(): void {
    const name = this.name();
    if (!name) return;
    this.api.get<Connection>(`/connections/${name}`).subscribe({
      next: (c) => {
        this.m = fromConnection(c);
        this.version.set(c.version);
        this.stored.set(c.secrets);
        this.cdr.markForCheck(); // the model is a plain object: tell zoneless CD it changed
      },
      error: (p) => this.notifications.problem(p),
    });
  }

  secretPlaceholder(path: SecretPath, fallback = ''): string {
    return this.stored()[path] ? '•••••••• stored — leave blank to keep' : fallback;
  }

  toggleClear(path: string): void {
    this.clearSecrets.update((all) =>
      all.includes(path) ? all.filter((p) => p !== path) : [...all, path],
    );
  }

  private body() {
    return {
      name: this.m.name.trim(),
      description: this.m.description,
      config: toConfig(this.m),
      clearSecrets: this.clearSecrets(),
    };
  }

  async test(): Promise<void> {
    this.testing.set(true);
    this.testResult.set(null);
    try {
      this.testResult.set(
        await firstValueFrom(this.api.post<TestResult>('/connections/test', this.body())),
      );
    } catch (p) {
      this.notifications.problem(p);
    } finally {
      this.testing.set(false);
    }
  }

  async save(): Promise<void> {
    this.saving.set(true);
    try {
      if (this.editing()) {
        await firstValueFrom(
          this.api.put(`/connections/${this.name()}`, this.body(), this.version()),
        );
      } else {
        await firstValueFrom(this.api.post('/connections', this.body()));
      }
      this.notifications.success(
        `Saved ${this.m.name}`,
        'Workers pick up the change within seconds.',
      );
      await this.router.navigateByUrl('/connections');
    } catch (p) {
      this.notifications.problem(p);
    } finally {
      this.saving.set(false);
    }
  }
}
