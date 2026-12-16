import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { JsonPipe } from '@angular/common';
import { ApiService } from '../../core/api/api.service';
import { AuditEntry, Page } from '../../core/api/models';
import { dateTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';

@Component({
  selector: 'app-audit-log',
  imports: [FormsModule, JsonPipe],
  template: `
    <header class="mb-6">
      <h1>Audit log</h1>
      <p class="muted">
        Every change to definitions, accounts and runs requested by people. Secrets are never
        recorded.
      </p>
    </header>
    <div class="mb-4 flex flex-wrap items-end gap-3">
      <div>
        <label class="label">Actor</label
        ><input class="input w-48" [(ngModel)]="actor" (change)="reset()" placeholder="anyone" />
      </div>
      <div>
        <label class="label">Target</label>
        <select class="input w-44" [(ngModel)]="targetType" (change)="reset()">
          <option value="">all</option>
          <option value="pipeline">pipeline</option>
          <option value="connection">connection</option>
          <option value="user">user</option>
          <option value="definitions">import</option>
        </select>
      </div>
    </div>
    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>When</th>
            <th>Actor</th>
            <th>Action</th>
            <th>Target</th>
            <th>Detail</th>
          </tr>
        </thead>
        <tbody>
          @for (e of entries(); track e.id) {
            <tr>
              <td class="whitespace-nowrap">{{ date(e.at) }}</td>
              <td>{{ e.actor }}</td>
              <td>
                <code>{{ e.action }}</code>
              </td>
              <td>
                {{ e.targetType }} <span class="font-mono">{{ e.targetId }}</span>
              </td>
              <td class="max-w-md truncate font-mono text-[12px] text-ink-2">
                {{ e.detail ? (e.detail | json) : '' }}
              </td>
            </tr>
          } @empty {
            <tr>
              <td colspan="5" class="muted">Nothing recorded.</td>
            </tr>
          }
        </tbody>
      </table>
      @if (entries().length < total()) {
        <div class="border-t border-rule px-5 py-3">
          <button class="btn btn-sm" type="button" (click)="more()">Load more</button>
        </div>
      }
    </section>
  `,
})
export class AuditLog {
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly entries = signal<AuditEntry[]>([]);
  readonly total = signal(0);
  actor = '';
  targetType = '';
  private limit = 50;
  readonly date = dateTime;

  constructor() {
    this.load();
  }

  load(): void {
    this.api
      .get<Page<AuditEntry>>('/audit', {
        actor: this.actor.trim(),
        targetType: this.targetType,
        limit: this.limit,
      })
      .subscribe({
        next: (p) => {
          this.entries.set(p.items);
          this.total.set(p.total);
        },
        error: (e) => this.notifications.problem(e),
      });
  }

  reset(): void {
    this.limit = 50;
    this.load();
  }

  more(): void {
    this.limit += 50;
    this.load();
  }
}
