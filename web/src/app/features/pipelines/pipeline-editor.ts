/* eslint-disable @typescript-eslint/no-explicit-any */
import { Component, computed, inject, input, OnInit, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import {
  Connection,
  FieldProblem,
  Pipeline,
  Preview,
  Problem,
  Validation,
} from '../../core/api/models';
import { Notifications } from '../../shared/notifications';
import { DestinationEditor, SourceEditor, TransformEditor } from './pipeline-editors';
import {
  Doc,
  TRANSFORM_TYPES,
  docOf,
  fromYaml,
  newDoc,
  newTransform,
  requestOf,
  toYaml,
} from './pipeline-model';

@Component({
  selector: 'app-pipeline-editor',
  imports: [FormsModule, RouterLink, SourceEditor, TransformEditor, DestinationEditor],
  template: `
    <header class="mb-4">
      <a [routerLink]="id() ? ['/pipelines', id()] : ['/pipelines']" class="text-[12.5px]"
        >← {{ id() ? id() : 'Pipelines' }}</a
      >
      <div class="mt-1 flex flex-wrap items-center justify-between gap-3">
        <h1>{{ id() ? 'Edit ' + id() : 'New pipeline' }}</h1>
        <div class="flex gap-2">
          <button class="btn" type="button" [disabled]="busy()" (click)="validate()">
            Validate
          </button>
          <button class="btn" type="button" [disabled]="busy()" (click)="preview()">
            Preview data
          </button>
          <button class="btn btn-primary" type="button" [disabled]="busy()" (click)="save()">
            {{ busy() === 'save' ? 'Saving…' : 'Save' }}
          </button>
        </div>
      </div>
    </header>

    <nav class="mb-5 flex border-b border-rule">
      <button
        type="button"
        class="tab"
        [class.tab-active]="tab() === 'form'"
        (click)="switchTab('form')"
      >
        Form
      </button>
      <button
        type="button"
        class="tab"
        [class.tab-active]="tab() === 'yaml'"
        (click)="switchTab('yaml')"
      >
        YAML
      </button>
    </nav>

    @if (problems().length) {
      <div class="card mb-5 border-danger px-5 py-3">
        <strong class="text-danger">Not valid yet</strong>
        <ul class="mt-1 list-disc pl-5 text-ink-2">
          @for (p of problems(); track $index) {
            <li>
              @if (p.field) {
                <code>{{ p.field }}</code>
              }
              {{ p.message }}
            </li>
          }
        </ul>
      </div>
    } @else if (validated()) {
      <div class="card mb-5 border-ok px-5 py-3 text-ok">
        Valid — the pipeline builds against the real adapters and connections.
      </div>
    }

    @if (tab() === 'yaml') {
      <section class="card card-body">
        <textarea
          class="input h-[60vh] font-mono text-[12.5px]"
          spellcheck="false"
          [(ngModel)]="yamlText"
        ></textarea>
        @if (yamlError()) {
          <p class="field-error">{{ yamlError() }}</p>
        }
        <p class="hint">Same shape as a pipeline in a config file. Unknown keys are kept.</p>
      </section>
    } @else {
      @let d = doc();
      <div class="space-y-5">
        <section class="card card-body grid gap-4 sm:grid-cols-3">
          <div>
            <label class="label" for="p-id">Id</label>
            <input
              class="input font-mono"
              id="p-id"
              [(ngModel)]="d['id']"
              [disabled]="!!id()"
              placeholder="orders-sync"
            />
          </div>
          <div class="sm:col-span-2">
            <label class="label" for="p-desc">Description</label>
            <input class="input" id="p-desc" [(ngModel)]="d['description']" />
          </div>
          <div>
            <label class="label" for="p-sched">Schedule</label>
            <select
              class="input"
              id="p-sched"
              [ngModel]="scheduleMode()"
              (ngModelChange)="setScheduleMode($event)"
            >
              <option value="interval">Every… (interval)</option>
              <option value="cron">Cron expression</option>
            </select>
          </div>
          @if (scheduleMode() === 'interval') {
            <div>
              <label class="label" for="p-iv">Interval</label>
              <input
                class="input"
                id="p-iv"
                [(ngModel)]="d['schedule']['interval']"
                placeholder="5m"
              />
              <p class="hint">Go duration: 30s, 5m, 1h. Slots align to the Unix epoch.</p>
            </div>
          } @else {
            <div>
              <label class="label" for="p-cron">Cron</label>
              <input
                class="input font-mono"
                id="p-cron"
                [(ngModel)]="d['schedule']['cron']"
                placeholder="*/5 * * * *"
              />
            </div>
            <div>
              <label class="label" for="p-tz">Timezone</label>
              <input
                class="input"
                id="p-tz"
                [(ngModel)]="d['schedule']['timezone']"
                placeholder="UTC"
              />
            </div>
          }
          <label class="inline-flex items-center gap-2 sm:col-span-3">
            <input type="checkbox" class="accent-accent" [(ngModel)]="d['enabled']" /> Enabled
            (scheduled by workers)
          </label>
        </section>

        <section class="card">
          <div class="card-head"><h2>Source</h2></div>
          <div class="card-body">
            <app-source-editor [src]="d['source']" [connections]="connections()" />
          </div>
        </section>

        <section class="card">
          <div class="card-head">
            <h2>Transforms <span class="muted font-normal">(applied in order)</span></h2>
            <select class="input max-w-48" #add (change)="addTransform(add.value); add.value = ''">
              <option value="">Add transform…</option>
              @for (t of transformTypes; track t) {
                <option [value]="t">{{ t }}</option>
              }
            </select>
          </div>
          <div class="divide-y divide-rule">
            @for (t of d['transforms']; track $index; let i = $index, last = $last) {
              <div class="card-body">
                <div class="mb-3 flex items-center justify-between">
                  <span class="pill pill-muted">step {{ i + 1 }}</span>
                  <span class="flex gap-1">
                    <button
                      class="btn btn-sm"
                      type="button"
                      [disabled]="i === 0"
                      (click)="move(i, -1)"
                    >
                      ↑
                    </button>
                    <button class="btn btn-sm" type="button" [disabled]="last" (click)="move(i, 1)">
                      ↓
                    </button>
                    <button class="btn btn-sm" type="button" (click)="d['transforms'].splice(i, 1)">
                      Remove
                    </button>
                  </span>
                </div>
                <app-transform-editor [tf]="t" />
              </div>
            } @empty {
              <p class="card-body muted">No transforms: records are loaded as extracted.</p>
            }
          </div>
        </section>

        <section class="card">
          <div class="card-head"><h2>Destination</h2></div>
          <div class="card-body">
            <app-destination-editor [dst]="d['destination']" [connections]="connections()" />
          </div>
        </section>

        <details class="card">
          <summary class="card-head cursor-pointer">
            <h2>Run policy and limits</h2>
            <span class="muted">defaults apply when empty</span>
          </summary>
          <div class="card-body grid gap-4 sm:grid-cols-4">
            @for (f of policyFields; track f.key) {
              <div>
                <label class="label">{{ f.label }}</label>
                <input
                  class="input"
                  [type]="f.number ? 'number' : 'text'"
                  [placeholder]="f.placeholder"
                  [ngModel]="get(f.key)"
                  (ngModelChange)="set(f.key, $event, f.number)"
                />
              </div>
            }
          </div>
        </details>
      </div>
    }

    @if (previewResult(); as pv) {
      <section class="card mt-6 overflow-hidden">
        <div class="card-head">
          <h2>Preview</h2>
          <span class="muted"
            >{{ pv.extracted }} extracted → {{ pv.output }} after transforms ·
            {{ pv.durationMs }} ms · nothing was written</span
          >
        </div>
        @if (pv.records.length) {
          <div class="overflow-auto">
            <table class="table">
              <thead>
                <tr>
                  @for (c of previewColumns(); track c) {
                    <th>{{ c }}</th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (r of pv.records; track $index) {
                  <tr>
                    @for (c of previewColumns(); track c) {
                      <td class="font-mono text-[12.5px] whitespace-nowrap">{{ show(r[c]) }}</td>
                    }
                  </tr>
                }
              </tbody>
            </table>
          </div>
        } @else {
          <p class="card-body muted">
            The source returned no records (or the transforms filtered all of them).
          </p>
        }
      </section>
    }
  `,
})
export class PipelineEditor implements OnInit {
  readonly id = input<string>();
  private readonly api = inject(ApiService);
  private readonly router = inject(Router);
  private readonly notifications = inject(Notifications);

  readonly doc = signal<Doc>(newDoc());
  readonly connections = signal<Connection[]>([]);
  readonly tab = signal<'form' | 'yaml'>('form');
  readonly busy = signal<'' | 'save' | 'validate' | 'preview'>('');
  readonly problems = signal<FieldProblem[]>([]);
  readonly validated = signal(false);
  readonly yamlError = signal<string | null>(null);
  readonly previewResult = signal<Preview | null>(null);
  readonly transformTypes = TRANSFORM_TYPES;
  yamlText = '';
  private version?: number;

  readonly previewColumns = computed(() => {
    const cols = new Set<string>();
    for (const r of this.previewResult()?.records ?? []) Object.keys(r).forEach((k) => cols.add(k));
    return [...cols];
  });

  readonly policyFields = [
    { key: 'batch.size', label: 'Batch size', placeholder: '500', number: true },
    { key: 'batch.buffer', label: 'Buffered batches', placeholder: '4', number: true },
    { key: 'batch.transform_workers', label: 'Transform workers', placeholder: '1', number: true },
    { key: 'batch.load_workers', label: 'Load workers', placeholder: '1', number: true },
    { key: 'max_attempts', label: 'Attempts per slot', placeholder: '3', number: true },
    { key: 'run_timeout', label: 'Run timeout', placeholder: '1h', number: false },
    { key: 'misfire_grace', label: 'Misfire grace', placeholder: '15m', number: false },
    { key: 'run_retry_delay', label: 'Retry delay', placeholder: '30s', number: false },
    { key: 'retry.max_attempts', label: 'Op retries', placeholder: '5', number: true },
    { key: 'retry.initial_backoff', label: 'Initial backoff', placeholder: '200ms', number: false },
    { key: 'retry.max_backoff', label: 'Max backoff', placeholder: '30s', number: false },
    { key: 'retry.max_retry_after', label: 'Max Retry-After', placeholder: '5m', number: false },
  ];

  ngOnInit(): void {
    this.api.get<Connection[]>('/connections').subscribe({ next: (c) => this.connections.set(c) });
    const id = this.id();
    if (id) {
      this.api.get<Pipeline>(`/pipelines/${id}`).subscribe({
        next: (p) => {
          this.version = p.version;
          this.doc.set(docOf(p));
        },
        error: (e) => this.notifications.problem(e),
      });
    }
  }

  scheduleMode(): 'cron' | 'interval' {
    // Stored specs may carry the unused field as an empty string.
    const s = this.doc()['schedule'];
    return s?.cron || (s?.cron !== undefined && !s?.interval) ? 'cron' : 'interval';
  }

  setScheduleMode(mode: 'cron' | 'interval'): void {
    const d = this.doc();
    d['schedule'] = mode === 'cron' ? { cron: '0 * * * *', timezone: 'UTC' } : { interval: '5m' };
  }

  addTransform(type: string): void {
    if (!type) return;
    const d = this.doc();
    d['transforms'] = [...(d['transforms'] ?? []), newTransform(type)];
  }

  move(i: number, delta: number): void {
    const list = this.doc()['transforms'] as Doc[];
    const [t] = list.splice(i, 1);
    list.splice(i + delta, 0, t);
  }

  get(path: string): unknown {
    return path.split('.').reduce<any>((o, k) => (o ? o[k] : undefined), this.doc());
  }

  set(path: string, value: string, numeric: boolean): void {
    const keys = path.split('.');
    let o = this.doc();
    for (const k of keys.slice(0, -1)) o = o[k] ??= {};
    const v = numeric ? (value === '' || value === null ? '' : Number(value)) : value;
    o[keys[keys.length - 1]] = v;
  }

  switchTab(tab: 'form' | 'yaml'): void {
    if (tab === this.tab()) return;
    if (tab === 'yaml') {
      this.yamlText = toYaml(this.doc());
      this.tab.set('yaml');
      return;
    }
    if (this.applyYaml()) this.tab.set('form');
  }

  /** Parses the YAML tab into the document; false (and an error) if it is not valid YAML. */
  private applyYaml(): boolean {
    try {
      const parsed = fromYaml(this.yamlText);
      if (this.id()) parsed['id'] = this.id();
      parsed['transforms'] ??= [];
      parsed['source'] ??= {};
      parsed['destination'] ??= {};
      parsed['schedule'] ??= {};
      this.doc.set(parsed);
      this.yamlError.set(null);
      return true;
    } catch (e) {
      this.yamlError.set((e as Error).message);
      return false;
    }
  }

  private body() {
    if (this.tab() === 'yaml' && !this.applyYaml()) {
      throw new Error('invalid yaml');
    }
    const body = requestOf(this.doc());
    if (this.id()) body.id = this.id()!;
    return body;
  }

  async validate(): Promise<void> {
    this.busy.set('validate');
    try {
      const v = await firstValueFrom(this.api.post<Validation>('/pipelines/validate', this.body()));
      this.problems.set(v.problems);
      this.validated.set(v.valid);
    } catch (e) {
      if ((e as Error).message !== 'invalid yaml') this.notifications.problem(e);
    } finally {
      this.busy.set('');
    }
  }

  async preview(): Promise<void> {
    this.busy.set('preview');
    this.previewResult.set(null);
    try {
      const { id, description, enabled, spec } = this.body();
      this.previewResult.set(
        await firstValueFrom(
          this.api.post<Preview>('/pipelines/preview', {
            id: id || undefined,
            description,
            enabled,
            spec,
          }),
        ),
      );
      this.problems.set([]);
    } catch (e) {
      const p = e as Problem;
      if (p?.errors?.length) {
        this.problems.set(p.errors);
      } else if ((e as Error).message !== 'invalid yaml') {
        this.notifications.problem(e);
      }
    } finally {
      this.busy.set('');
    }
  }

  async save(): Promise<void> {
    this.busy.set('save');
    try {
      const body = this.body();
      const saved = this.id()
        ? await firstValueFrom(
            this.api.put<Pipeline>(`/pipelines/${this.id()}`, body, this.version),
          )
        : await firstValueFrom(this.api.post<Pipeline>('/pipelines', body));
      this.notifications.success(
        `Saved ${saved.id}`,
        'Workers apply the new definition within seconds.',
      );
      await this.router.navigate(['/pipelines', saved.id]);
    } catch (e) {
      const p = e as Problem;
      if (p?.status === 422 && p.errors?.length) {
        this.problems.set(p.errors);
        this.validated.set(false);
      } else if ((e as Error).message !== 'invalid yaml') {
        this.notifications.problem(e);
      }
    } finally {
      this.busy.set('');
    }
  }

  show(v: unknown): string {
    if (v === null || v === undefined) return '∅';
    return typeof v === 'object' ? JSON.stringify(v) : String(v);
  }
}
