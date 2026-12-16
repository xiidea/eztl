import { Component, inject, input, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { RouterLink } from '@angular/router';
import { ApiService } from '../../core/api/api.service';
import { Page, Run } from '../../core/api/models';
import { count, dateTime, duration } from '../../shared/format';
import { Notifications } from '../../shared/notifications';
import { poll } from '../../shared/poller';
import { StatusPill } from '../../shared/status-pill';

@Component({
  selector: 'app-run-list',
  imports: [FormsModule, RouterLink, StatusPill],
  template: `
    <header class="mb-6">
      <h1>Runs</h1>
      <p class="muted">
        Every scheduled or requested slot, newest first. One row per run key — never duplicated
        across workers.
      </p>
    </header>
    <div class="mb-4 flex flex-wrap items-end gap-3">
      <div>
        <label class="label" for="r-p">Pipeline</label
        ><input
          class="input w-56 font-mono"
          id="r-p"
          [(ngModel)]="pipelineFilter"
          (change)="reset()"
          placeholder="all"
        />
      </div>
      <div>
        <label class="label" for="r-s">Status</label>
        <select class="input w-44" id="r-s" [(ngModel)]="statusFilter" (change)="reset()">
          <option value="">all</option>
          <option value="running">running</option>
          <option value="succeeded">succeeded</option>
          <option value="failed">failed</option>
          <option value="interrupted">interrupted</option>
        </select>
      </div>
    </div>
    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>Pipeline</th>
            <th>Slot</th>
            <th>Status</th>
            <th>Attempt</th>
            <th>Worker</th>
            <th>Duration</th>
            <th>In / out</th>
          </tr>
        </thead>
        <tbody>
          @for (r of runs(); track r.runKey) {
            <tr [title]="r.error ?? ''">
              <td>
                <a [routerLink]="['/pipelines', r.pipelineId]" class="font-medium">{{
                  r.pipelineId
                }}</a>
              </td>
              <td>{{ date(r.scheduledAt) }}</td>
              <td><app-status [value]="r.status" /></td>
              <td>{{ r.attempt }}</td>
              <td class="font-mono text-[12.5px]">{{ r.owner }}</td>
              <td>{{ dur(r.durationMs) }}</td>
              <td>{{ count(r.recordsIn) }} / {{ count(r.recordsOut) }}</td>
            </tr>
            @if (r.error) {
              <tr>
                <td colspan="7" class="!pt-0">
                  <p class="line-clamp-2 text-[12.5px] text-danger">{{ r.error }}</p>
                </td>
              </tr>
            }
          } @empty {
            <tr>
              <td colspan="7" class="muted">No runs match.</td>
            </tr>
          }
        </tbody>
      </table>
      <div class="flex items-center justify-between border-t border-rule px-5 py-3">
        <span class="muted">{{ runs().length }} of {{ total() }}</span>
        @if (runs().length < total()) {
          <button class="btn btn-sm" type="button" (click)="more()">Load more</button>
        }
      </div>
    </section>
  `,
})
export class RunList {
  /** ?status=failed from the dashboard link. */
  readonly status = input<string>();
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly runs = signal<Run[]>([]);
  readonly total = signal(0);
  pipelineFilter = '';
  statusFilter = '';
  private limit = 50;
  private initialised = false;
  readonly count = count;
  readonly date = dateTime;
  readonly dur = duration;

  constructor() {
    poll(() => this.load());
  }

  load(): void {
    if (!this.initialised) {
      this.statusFilter = this.status() ?? '';
      this.initialised = true;
    }
    this.api
      .get<Page<Run>>('/runs', {
        pipeline: this.pipelineFilter.trim(),
        status: this.statusFilter,
        limit: this.limit,
      })
      .subscribe({
        next: (p) => {
          this.runs.set(p.items);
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
