import { Component, inject, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { Connection, TestResult } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';
import { ConfirmButton } from '../../shared/confirm-button';
import { relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';

@Component({
  selector: 'app-connection-list',
  imports: [RouterLink, ConfirmButton],
  template: `
    <header class="mb-6 flex items-end justify-between">
      <div>
        <h1>Connections</h1>
        <p class="muted">
          Databases and HTTP APIs that pipelines read from and write to. Secrets are write-only.
        </p>
      </div>
      @if (auth.canManage()) {
        <a class="btn btn-primary" routerLink="/connections/new">New connection</a>
      }
    </header>
    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Target</th>
            <th>Used by</th>
            <th>Updated</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          @for (c of connections(); track c.name) {
            <tr>
              <td>
                <span class="font-medium">{{ c.name }}</span>
                @if (c.readOnly) {
                  <span class="pill pill-info ml-2" title="Source only: destinations cannot use it"
                    >read-only</span
                  >
                }
                @if (c.managed === 'file') {
                  <span class="pill pill-muted ml-2" title="Defined in the worker config file"
                    >config file</span
                  >
                }
                @if (c.description) {
                  <p class="text-[12.5px] text-ink-3">{{ c.description }}</p>
                }
              </td>
              <td>
                <span class="pill pill-info">{{ c.type }}</span>
              </td>
              <td class="max-w-[22rem] truncate font-mono text-[12.5px] text-ink-2">
                {{ target(c) }}
              </td>
              <td>
                @for (p of c.usedBy; track p) {
                  <a class="mr-2" [routerLink]="['/pipelines', p]">{{ p }}</a>
                } @empty {
                  <span class="muted">—</span>
                }
              </td>
              <td class="muted">{{ rel(c.updatedAt) }}</td>
              <td class="text-right whitespace-nowrap">
                @if (c.managed === 'database' && auth.canManage()) {
                  <span class="inline-flex items-center gap-1.5">
                    @if (results()[c.name]; as r) {
                      <span
                        class="pill"
                        [class.pill-ok]="r.ok"
                        [class.pill-danger]="!r.ok"
                        [title]="r.detail"
                        >{{ r.ok ? 'OK' : 'Failed' }} · {{ r.latencyMs }} ms</span
                      >
                    }
                    <button
                      class="btn btn-sm"
                      type="button"
                      [disabled]="testing() === c.name"
                      (click)="test(c)"
                    >
                      {{ testing() === c.name ? 'Testing…' : 'Test' }}
                    </button>
                    <a class="btn btn-sm" [routerLink]="['/connections', c.name, 'edit']">Edit</a>
                    <app-confirm-button
                      label="Delete"
                      [question]="'Delete ' + c.name + '?'"
                      [disabled]="c.usedBy.length > 0"
                      (confirmed)="remove(c)"
                    />
                  </span>
                }
              </td>
            </tr>
          } @empty {
            <tr>
              <td colspan="6" class="muted">No connections yet.</td>
            </tr>
          }
        </tbody>
      </table>
    </section>
  `,
})
export class ConnectionList {
  readonly auth = inject(AuthService);
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly connections = signal<Connection[]>([]);
  readonly testing = signal<string | null>(null);
  readonly results = signal<Record<string, TestResult>>({});
  readonly rel = (iso?: string) => relativeTime(iso);

  constructor() {
    this.load();
  }

  load(): void {
    this.api.get<Connection[]>('/connections').subscribe({
      next: (c) => this.connections.set(c),
      error: (p) => this.notifications.problem(p),
    });
  }

  target(c: Connection): string {
    if (c.type === 'http') return String(c.config['base_url'] ?? '');
    return c.secrets.dsn
      ? 'DSN stored (encrypted)'
      : c.managed === 'file'
        ? 'from worker config'
        : '';
  }

  async test(c: Connection): Promise<void> {
    this.testing.set(c.name);
    try {
      const r = await firstValueFrom(this.api.post<TestResult>(`/connections/${c.name}/test`));
      this.results.update((all) => ({ ...all, [c.name]: r }));
    } catch (p) {
      this.notifications.problem(p);
    } finally {
      this.testing.set(null);
    }
  }

  async remove(c: Connection): Promise<void> {
    try {
      await firstValueFrom(this.api.delete(`/connections/${c.name}`, c.version));
      this.notifications.success(`Deleted ${c.name}`);
      this.load();
    } catch (p) {
      this.notifications.problem(p);
    }
  }
}
