import { Component, inject, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ApiService } from '../../core/api/api.service';
import { Dashboard as DashboardData } from '../../core/api/models';
import { count, relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';
import { poll } from '../../shared/poller';
import { StatusPill } from '../../shared/status-pill';

@Component({
  selector: 'app-dashboard',
  imports: [RouterLink, StatusPill],
  template: `
    <header class="mb-6 flex items-end justify-between">
      <div>
        <h1>Dashboard</h1>
        <p class="muted">Health of every pipeline and worker. Refreshes every 10 seconds.</p>
      </div>
    </header>
    @if (data(); as d) {
      <section class="mb-6 grid grid-cols-2 gap-4 lg:grid-cols-5">
        <div class="card card-body">
          <p class="muted text-[12.5px]">Pipelines</p>
          <p class="mt-1 text-2xl font-semibold">
            {{ d.pipelines.enabled
            }}<span class="text-base font-normal text-ink-3">
              / {{ d.pipelines.total }} enabled</span
            >
          </p>
        </div>
        <div class="card card-body">
          <p class="muted text-[12.5px]">Running now</p>
          <p class="mt-1 text-2xl font-semibold">{{ d.pipelines.running }}</p>
        </div>
        <div class="card card-body" [class.border-danger]="d.pipelines.failing > 0">
          <p class="muted text-[12.5px]">Failing</p>
          <p class="mt-1 text-2xl font-semibold" [class.text-danger]="d.pipelines.failing > 0">
            {{ d.pipelines.failing }}
          </p>
        </div>
        <div class="card card-body">
          <p class="muted text-[12.5px]">Records loaded (24h)</p>
          <p class="mt-1 text-2xl font-semibold">{{ count(d.recordsLoaded24h) }}</p>
        </div>
        <div class="card card-body" [class.border-warn]="d.instances.live === 0">
          <p class="muted text-[12.5px]">Workers</p>
          <p class="mt-1 text-2xl font-semibold">
            {{ d.instances.live }}
            @if (d.instances.stale) {
              <span class="text-base font-normal text-warn"> +{{ d.instances.stale }} stale</span>
            }
          </p>
        </div>
      </section>

      @if (d.instances.live === 0) {
        <div class="card mb-6 border-warn bg-warn-wash px-5 py-3 text-warn">
          No worker has reported in the last minute: pipelines are not being scheduled. Check the
          worker deployment.
        </div>
      }

      <div class="grid gap-6 xl:grid-cols-[2fr_1fr]">
        <section class="card">
          <div class="card-head">
            <h2>Pipelines</h2>
            <a routerLink="/pipelines">All pipelines →</a>
          </div>
          <table class="table">
            <thead>
              <tr>
                <th>Pipeline</th>
                <th>Last run</th>
                <th>Runs 24h</th>
                <th>Loaded 24h</th>
                <th>Next</th>
              </tr>
            </thead>
            <tbody>
              @for (h of d.health; track h.id) {
                <tr>
                  <td>
                    <a [routerLink]="['/pipelines', h.id]" class="font-medium">{{ h.id }}</a>
                    @if (!h.enabled) {
                      <app-status value="disabled" class="ml-2" />
                    }
                    @if (h.running) {
                      <app-status value="running" class="ml-2" />
                    }
                  </td>
                  <td>
                    <app-status [value]="h.lastStatus" />
                    <span class="ml-1 muted">{{ rel(h.lastRunAt) }}</span>
                  </td>
                  <td>
                    {{ h.runs24h }}
                    @if (h.failed24h) {
                      <span class="text-danger"> ({{ h.failed24h }} failed)</span>
                    }
                  </td>
                  <td>{{ count(h.recordsLoaded24h) }}</td>
                  <td class="muted">{{ h.enabled ? rel(h.nextRunAt) : '—' }}</td>
                </tr>
              } @empty {
                <tr>
                  <td colspan="5" class="muted">
                    No pipelines yet. <a routerLink="/pipelines/new">Create one</a>.
                  </td>
                </tr>
              }
            </tbody>
          </table>
        </section>
        <section class="card">
          <div class="card-head">
            <h2>Recent failures</h2>
            <a routerLink="/runs" [queryParams]="{ status: 'failed' }">All →</a>
          </div>
          <ul class="divide-y divide-rule">
            @for (r of d.recentFailures; track r.runKey) {
              <li class="px-5 py-3">
                <div class="flex justify-between gap-2">
                  <a [routerLink]="['/pipelines', r.pipelineId]" class="font-medium">{{
                    r.pipelineId
                  }}</a>
                  <span class="muted text-[12.5px]">{{ rel(r.finishedAt ?? r.scheduledAt) }}</span>
                </div>
                <p class="mt-1 line-clamp-2 text-[12.5px] text-ink-2">
                  {{ r.error || 'No error message' }}
                </p>
              </li>
            } @empty {
              <li class="px-5 py-4 muted">No failed runs. 🎉</li>
            }
          </ul>
        </section>
      </div>
    } @else {
      <p class="muted">Loading…</p>
    }
  `,
})
export class Dashboard {
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly data = signal<DashboardData | null>(null);
  readonly count = count;
  readonly rel = (iso?: string) => relativeTime(iso);
  private failedOnce = false;

  constructor() {
    poll(() =>
      this.api.get<DashboardData>('/dashboard').subscribe({
        next: (d) => {
          this.data.set(d);
          this.failedOnce = false;
        },
        error: (p) => {
          if (!this.failedOnce) this.notifications.problem(p);
          this.failedOnce = true;
        },
      }),
    );
  }
}
