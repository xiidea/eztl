import { Component, computed, inject, input, signal } from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { stringify } from 'yaml';
import { ApiService } from '../../core/api/api.service';
import { Checkpoint, Page, Pipeline, Problem, Run } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';
import { ConfirmButton } from '../../shared/confirm-button';
import { count, dateTime, duration, relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';
import { poll } from '../../shared/poller';
import { StatusPill } from '../../shared/status-pill';
import { RunNow } from './run-now';

@Component({
  selector: 'app-pipeline-detail',
  imports: [RouterLink, StatusPill, ConfirmButton],
  template: `
    <header class="mb-6">
      <a routerLink="/pipelines" class="text-[12.5px]">← Pipelines</a>
      @if (pipeline(); as p) {
        <div class="mt-1 flex flex-wrap items-center justify-between gap-3">
          <div class="flex items-center gap-3">
            <h1>{{ p.id }}</h1>
            <app-status [value]="p.enabled ? 'enabled' : 'disabled'" />
            @if (p.lease) {
              <span class="pill pill-info">running on {{ p.lease.holder }}</span>
            }
          </div>
          <div class="flex flex-wrap gap-2">
            @if (auth.canOperate()) {
              <button
                class="btn btn-primary"
                type="button"
                [disabled]="!p.enabled"
                (click)="runNow.trigger(p.id, reload)"
              >
                Run now
              </button>
              <button class="btn" type="button" (click)="toggle(p)">
                {{ p.enabled ? 'Disable' : 'Enable' }}
              </button>
            }
            @if (auth.canManage()) {
              <a class="btn" [routerLink]="['/pipelines', p.id, 'edit']">Edit</a>
              <app-confirm-button
                label="Delete"
                [question]="'Delete ' + p.id + '? History is kept.'"
                (confirmed)="remove(p)"
              />
            }
          </div>
        </div>
        @if (p.description) {
          <p class="muted mt-1">{{ p.description }}</p>
        }
      }
    </header>

    @if (pipeline(); as p) {
      <div class="mb-6 grid gap-6 lg:grid-cols-2">
        <section class="card card-body">
          <h2 class="mb-3">Overview</h2>
          <dl class="kv">
            <dt>Schedule</dt>
            <dd>{{ p.schedule }}</dd>
            <dt>Next run</dt>
            <dd>{{ p.enabled ? date(p.nextRunAt) : 'disabled' }}</dd>
            <dt>Source</dt>
            <dd>
              <code>{{ p.spec['source']?.type }}</code> ·
              {{ p.spec['source']?.connection ?? p.spec['source']?.url }}
            </dd>
            <dt>Destination</dt>
            <dd>
              <code>{{ p.spec['destination']?.type }}</code> ·
              {{ p.spec['destination']?.connection }} → {{ p.spec['destination']?.table }}
            </dd>
            <dt>Transforms</dt>
            <dd>{{ transformSummary() || 'none' }}</dd>
            <dt>Runs (24h)</dt>
            <dd>{{ statsSummary() }}</dd>
            <dt>Version</dt>
            <dd>v{{ p.version }} · updated {{ rel(p.updatedAt) }} by {{ p.updatedBy }}</dd>
          </dl>
        </section>
        <section class="card card-body">
          <div class="mb-3 flex items-center justify-between">
            <h2>Checkpoint</h2>
            @if (auth.canManage() && checkpoint()) {
              <app-confirm-button
                label="Reset"
                question="Next run reloads from the beginning. Reset?"
                [disabled]="!!p.lease"
                (confirmed)="resetCheckpoint(p)"
              />
            }
          </div>
          @if (checkpoint(); as c) {
            <dl class="kv">
              <dt>Position</dt>
              <dd>
                <code class="break-all">{{ c.cursor }}</code>
              </dd>
              <dt>Saved by run</dt>
              <dd>{{ c.runKey }}</dd>
              <dt>Fencing token</dt>
              <dd>{{ c.fencingToken }}</dd>
              <dt>Saved</dt>
              <dd>{{ rel(c.updatedAt) }}</dd>
            </dl>
            @if (p.lease) {
              <p class="hint">Cannot reset while the pipeline is running.</p>
            }
          } @else {
            <p class="muted">No checkpoint yet — the next run starts from the beginning.</p>
          }
        </section>
      </div>

      <section class="card mb-6 overflow-hidden">
        <div class="card-head">
          <h2>Runs</h2>
          <span class="muted">{{ runsTotal() }} total</span>
        </div>
        <table class="table">
          <thead>
            <tr>
              <th>Slot</th>
              <th>Status</th>
              <th>Attempt</th>
              <th>Worker</th>
              <th>Duration</th>
              <th>Records in / out</th>
            </tr>
          </thead>
          <tbody>
            @for (r of runs(); track r.runKey) {
              <tr>
                <td>{{ date(r.scheduledAt) }}</td>
                <td><app-status [value]="r.status" /></td>
                <td>{{ r.attempt }}</td>
                <td class="font-mono text-[12.5px]">{{ r.owner }}</td>
                <td>{{ dur(r.durationMs) }}</td>
                <td>{{ count(r.recordsIn) }} / {{ count(r.recordsOut) }}</td>
              </tr>
              @if (r.error) {
                <tr>
                  <td colspan="6" class="!pt-0">
                    <pre
                      class="max-h-32 overflow-auto rounded bg-danger-wash p-2 whitespace-pre-wrap text-danger"
                      >{{ r.error }}</pre>
                  </td>
                </tr>
              }
            } @empty {
              <tr>
                <td colspan="6" class="muted">No runs yet.</td>
              </tr>
            }
          </tbody>
        </table>
        @if (runs().length < runsTotal()) {
          <div class="border-t border-rule px-5 py-3">
            <button class="btn btn-sm" type="button" (click)="more()">Load more</button>
          </div>
        }
      </section>

      <section class="card">
        <div class="card-head"><h2>Definition</h2></div>
        <pre class="overflow-auto p-5 text-ink-2">{{ yaml() }}</pre>
      </section>
    } @else if (error()) {
      <p class="field-error">{{ error() }}</p>
    } @else {
      <p class="muted">Loading…</p>
    }
  `,
})
export class PipelineDetail {
  readonly id = input.required<string>();
  readonly auth = inject(AuthService);
  readonly runNow = inject(RunNow);
  private readonly api = inject(ApiService);
  private readonly router = inject(Router);
  private readonly notifications = inject(Notifications);

  readonly pipeline = signal<Pipeline | null>(null);
  readonly checkpoint = signal<Checkpoint | null>(null);
  readonly runs = signal<Run[]>([]);
  readonly runsTotal = signal(0);
  readonly error = signal<string | null>(null);
  private limit = 20;

  readonly count = count;
  readonly date = dateTime;
  readonly dur = duration;
  readonly rel = (iso?: string) => relativeTime(iso);
  readonly yaml = computed(() => {
    const p = this.pipeline();
    return p
      ? stringify({
          id: p.id,
          description: p.description || undefined,
          enabled: p.enabled,
          ...p.spec,
        })
      : '';
  });
  readonly transformSummary = computed(() =>
    ((this.pipeline()?.spec['transforms'] as { type: string }[] | undefined) ?? [])
      .map((t) => t.type)
      .join(' → '),
  );
  readonly statsSummary = computed(() => {
    const s = this.pipeline()?.stats24h;
    if (!s) return 'none';
    const parts = Object.entries(s.byStatus).map(([k, v]) => `${v} ${k}`);
    return `${parts.join(', ')} · ${count(s.recordsOut)} records loaded`;
  });

  readonly reload = () => {
    const id = this.id();
    this.api.get<Pipeline>(`/pipelines/${id}`).subscribe({
      next: (p) => this.pipeline.set(p),
      error: (e: Problem) => this.error.set(e.detail ?? e.title),
    });
    this.api.get<Checkpoint>(`/pipelines/${id}/checkpoint`).subscribe({
      next: (c) => this.checkpoint.set(c),
      error: () => this.checkpoint.set(null),
    });
    this.api.get<Page<Run>>('/runs', { pipeline: id, limit: this.limit }).subscribe({
      next: (r) => {
        this.runs.set(r.items);
        this.runsTotal.set(r.total);
      },
    });
  };

  constructor() {
    poll(() => this.reload());
  }

  more(): void {
    this.limit += 20;
    this.reload();
  }

  async toggle(p: Pipeline): Promise<void> {
    try {
      const updated = await firstValueFrom(
        this.api.post<Pipeline>(
          `/pipelines/${p.id}/${p.enabled ? 'disable' : 'enable'}`,
          undefined,
          { ifMatch: p.version },
        ),
      );
      this.pipeline.set(updated);
      this.notifications.success(`${p.id} ${updated.enabled ? 'enabled' : 'disabled'}`);
    } catch (e) {
      this.notifications.problem(e);
    }
  }

  async resetCheckpoint(p: Pipeline): Promise<void> {
    try {
      await firstValueFrom(this.api.delete(`/pipelines/${p.id}/checkpoint`));
      this.notifications.success('Checkpoint reset', 'The next run starts from the beginning.');
      this.reload();
    } catch (e) {
      this.notifications.problem(e);
    }
  }

  async remove(p: Pipeline): Promise<void> {
    try {
      await firstValueFrom(this.api.delete(`/pipelines/${p.id}`, p.version));
      this.notifications.success(`Deleted ${p.id}`);
      await this.router.navigateByUrl('/pipelines');
    } catch (e) {
      this.notifications.problem(e);
    }
  }
}
