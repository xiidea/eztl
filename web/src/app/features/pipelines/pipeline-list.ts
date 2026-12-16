import { Component, inject, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { Pipeline } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';
import { count, relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';
import { poll } from '../../shared/poller';
import { StatusPill } from '../../shared/status-pill';
import { RunNow } from './run-now';

@Component({
  selector: 'app-pipeline-list',
  imports: [RouterLink, StatusPill],
  template: `
    <header class="mb-6 flex items-end justify-between">
      <div>
        <h1>Pipelines</h1>
        <p class="muted">Changes take effect on every worker within seconds — no restart.</p>
      </div>
      @if (auth.canManage()) {
        <a class="btn btn-primary" routerLink="/pipelines/new">New pipeline</a>
      }
    </header>
    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>Pipeline</th>
            <th>Schedule</th>
            <th>Last run</th>
            <th>Loaded 24h</th>
            <th>Next run</th>
            <th class="text-right">Actions</th>
          </tr>
        </thead>
        <tbody>
          @for (p of pipelines(); track p.id) {
            <tr>
              <td>
                <a class="font-medium" [routerLink]="['/pipelines', p.id]">{{ p.id }}</a>
                @if (p.lease) {
                  <span
                    class="pill pill-info ml-2"
                    [title]="'Fencing token ' + p.lease.fencingToken"
                    >running on {{ p.lease.holder }}</span
                  >
                }
                @if (p.description) {
                  <p class="text-[12.5px] text-ink-3">{{ p.description }}</p>
                }
              </td>
              <td class="text-ink-2">{{ p.schedule }}</td>
              <td>
                @if (p.lastRun; as r) {
                  <app-status [value]="r.status" />
                  <span class="muted ml-1">{{ rel(r.finishedAt ?? r.scheduledAt) }}</span>
                } @else {
                  <span class="muted">never</span>
                }
              </td>
              <td>{{ count(p.stats24h?.recordsOut) }}</td>
              <td class="muted">{{ p.enabled ? rel(p.nextRunAt) : '—' }}</td>
              <td class="text-right whitespace-nowrap">
                <span class="inline-flex items-center gap-1.5">
                  @if (auth.canOperate()) {
                    <label
                      class="mr-2 inline-flex cursor-pointer items-center gap-1.5 text-[12.5px]"
                      [title]="p.enabled ? 'Disable' : 'Enable'"
                    >
                      <input
                        type="checkbox"
                        class="accent-accent"
                        [checked]="p.enabled"
                        (change)="toggle(p)"
                      />
                      {{ p.enabled ? 'Enabled' : 'Disabled' }}
                    </label>
                    <button
                      class="btn btn-sm"
                      type="button"
                      [disabled]="!p.enabled"
                      (click)="runNow.trigger(p.id, load)"
                    >
                      Run now
                    </button>
                  } @else {
                    <app-status [value]="p.enabled ? 'enabled' : 'disabled'" />
                  }
                  @if (auth.canManage()) {
                    <a class="btn btn-sm" [routerLink]="['/pipelines', p.id, 'edit']">Edit</a>
                  }
                </span>
              </td>
            </tr>
          } @empty {
            <tr>
              <td colspan="6" class="muted">No pipelines yet.</td>
            </tr>
          }
        </tbody>
      </table>
    </section>
  `,
})
export class PipelineList {
  readonly auth = inject(AuthService);
  readonly runNow = inject(RunNow);
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly pipelines = signal<Pipeline[]>([]);
  readonly count = count;
  readonly rel = (iso?: string) => relativeTime(iso);
  readonly load = () =>
    this.api.get<Pipeline[]>('/pipelines').subscribe({
      next: (p) => this.pipelines.set(p),
      error: (e) => this.notifications.problem(e),
    });

  constructor() {
    poll(this.load);
  }

  async toggle(p: Pipeline): Promise<void> {
    try {
      await firstValueFrom(
        this.api.post(`/pipelines/${p.id}/${p.enabled ? 'disable' : 'enable'}`, undefined, {
          ifMatch: p.version,
        }),
      );
      this.notifications.success(`${p.id} ${p.enabled ? 'disabled' : 'enabled'}`);
    } catch (e) {
      this.notifications.problem(e);
    }
    this.load();
  }
}
