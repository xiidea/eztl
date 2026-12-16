/* eslint-disable @typescript-eslint/no-explicit-any */
import { Component, computed, effect, input, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Connection } from '../../core/api/models';
import {
  CAST_TYPES,
  Doc,
  FILTER_OPS,
  Row,
  TRANSFORM_TYPES,
  list,
  mapOf,
  newSource,
  newTransform,
  rowsOf,
  scalar,
  splitList,
} from './pipeline-model';

/** Edits `target[key]` (an object) as ordered key/value rows. */
@Component({
  selector: 'app-map-editor',
  imports: [FormsModule],
  template: `
    @for (r of rows(); track $index) {
      <div class="mb-2 flex gap-2">
        <input
          class="input font-mono"
          [placeholder]="keyLabel()"
          [ngModel]="r.key"
          (ngModelChange)="r.key = $event; sync()"
          [ngModelOptions]="{ standalone: true }"
        />
        <span class="self-center text-ink-3">{{ arrow() }}</span>
        <input
          class="input font-mono"
          [placeholder]="valueLabel()"
          [ngModel]="r.value"
          (ngModelChange)="r.value = $event; sync()"
          [ngModelOptions]="{ standalone: true }"
        />
        <button class="btn btn-sm" type="button" (click)="removeRow($index)">Remove</button>
      </div>
    }
    <button class="btn btn-sm" type="button" (click)="addRow()">{{ addLabel() }}</button>
  `,
})
export class MapEditor {
  readonly target = input.required<Doc>();
  readonly key = input.required<string>();
  readonly keyLabel = input('name');
  readonly valueLabel = input('value');
  readonly arrow = input('→');
  readonly addLabel = input('Add');
  readonly rows = signal<Row[]>([]);

  constructor() {
    // Rebuild when the edited object changes (e.g. after the YAML tab replaced the document).
    effect(() => this.rows.set(rowsOf(this.target()[this.key()])));
  }

  sync(): void {
    this.target()[this.key()] = mapOf(this.rows());
  }

  addRow(): void {
    this.rows.update((r) => [...r, { key: '', value: '' }]);
  }

  removeRow(i: number): void {
    this.rows.update((r) => r.filter((_, j) => j !== i));
    this.sync();
  }
}

/** Source settings for the rdbms and rest source types. */
@Component({
  selector: 'app-source-editor',
  imports: [FormsModule, MapEditor],
  template: `
    @let s = src();
    <div class="grid gap-4 sm:grid-cols-3">
      <div>
        <label class="label" for="s-type">Type</label>
        <select
          class="input"
          id="s-type"
          [ngModel]="s['type']"
          (ngModelChange)="changeType($event)"
          [ngModelOptions]="{ standalone: true }"
        >
          <option value="rdbms">Database table (rdbms)</option>
          <option value="rest">HTTP API (rest)</option>
        </select>
      </div>
      <div>
        <label class="label" for="s-conn">Connection</label>
        <select
          class="input"
          id="s-conn"
          [(ngModel)]="s['connection']"
          [ngModelOptions]="{ standalone: true }"
        >
          <option value="">— choose —</option>
          @for (c of usable(); track c.name) {
            <option [value]="c.name">{{ c.name }} ({{ c.type }})</option>
          }
        </select>
      </div>
      @if (s['type'] === 'rdbms') {
        <div>
          <label class="label" for="s-table">Table or view</label
          ><input
            class="input font-mono"
            id="s-table"
            [(ngModel)]="s['table']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="public.orders"
          />
        </div>
        <div>
          <label class="label" for="s-mode">Mode</label>
          <select
            class="input"
            id="s-mode"
            [(ngModel)]="s['mode']"
            [ngModelOptions]="{ standalone: true }"
          >
            <option value="keyset">keyset (incremental)</option>
            <option value="offset">offset (full pass)</option>
          </select>
        </div>
        <div>
          <label class="label" for="s-keys">Key columns</label>
          <input
            class="input font-mono"
            id="s-keys"
            [value]="list(s['key_columns'])"
            (change)="s['key_columns'] = split($event)"
            placeholder="updated_at, id"
          />
          <p class="hint">Unique and NOT NULL, e.g. <code>updated_at, id</code>.</p>
        </div>
        <div>
          <label class="label" for="s-cols">Columns</label>
          <input
            class="input font-mono"
            id="s-cols"
            [value]="list(s['columns'])"
            (change)="s['columns'] = split($event)"
            placeholder="all (*)"
          />
        </div>
        <div class="sm:col-span-2">
          <label class="label" for="s-where">Where</label>
          <input
            class="input font-mono"
            id="s-where"
            [(ngModel)]="s['where']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="updated_at < now() - interval '2 minutes'"
          />
          <p class="hint">
            Static SQL predicate. A lag on updated_at protects against late-committing transactions.
          </p>
        </div>
        <div>
          <label class="label" for="s-qt">Query timeout</label
          ><input
            class="input"
            id="s-qt"
            [(ngModel)]="s['query_timeout']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="60s"
          />
        </div>
      } @else {
        <div>
          <label class="label" for="s-path">Path</label
          ><input
            class="input font-mono"
            id="s-path"
            [(ngModel)]="s['path']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="/products"
          />
        </div>
        <div>
          <label class="label" for="s-rp">Records path</label
          ><input
            class="input font-mono"
            id="s-rp"
            [(ngModel)]="s['records_path']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="data.items (empty = root array)"
          />
        </div>
        <div>
          <label class="label" for="s-pt">Pagination</label>
          <select
            class="input"
            id="s-pt"
            [(ngModel)]="pagination()['type']"
            [ngModelOptions]="{ standalone: true }"
          >
            <option value="none">none</option>
            <option value="page">page number</option>
            <option value="offset">offset</option>
            <option value="cursor">cursor</option>
          </select>
        </div>
        @if (pagination()['type'] !== 'none') {
          <div>
            <label class="label" for="s-ps">Page size</label
            ><input
              class="input"
              id="s-ps"
              type="number"
              min="1"
              [(ngModel)]="pagination()['page_size']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="batch size"
            />
          </div>
          <div>
            <label class="label" for="s-sp">Size parameter</label
            ><input
              class="input font-mono"
              id="s-sp"
              [(ngModel)]="pagination()['size_param']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="limit"
            />
          </div>
        }
        @if (pagination()['type'] === 'page') {
          <div>
            <label class="label" for="s-pp">Page parameter</label
            ><input
              class="input font-mono"
              id="s-pp"
              [(ngModel)]="pagination()['page_param']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="page"
            />
          </div>
        }
        @if (pagination()['type'] === 'offset') {
          <div>
            <label class="label" for="s-op">Offset parameter</label
            ><input
              class="input font-mono"
              id="s-op"
              [(ngModel)]="pagination()['offset_param']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="offset"
            />
          </div>
        }
        @if (pagination()['type'] === 'cursor') {
          <div>
            <label class="label" for="s-cp">Cursor parameter</label
            ><input
              class="input font-mono"
              id="s-cp"
              [(ngModel)]="pagination()['cursor_param']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="after"
            />
          </div>
          <div>
            <label class="label" for="s-cpath">Next cursor path</label
            ><input
              class="input font-mono"
              id="s-cpath"
              [(ngModel)]="pagination()['cursor_path']"
              [ngModelOptions]="{ standalone: true }"
              placeholder="meta.next"
            />
          </div>
        }
        <div>
          <label class="label" for="s-mp">Max pages per run</label
          ><input
            class="input"
            id="s-mp"
            type="number"
            min="0"
            [(ngModel)]="s['max_pages']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="unlimited"
          />
        </div>
        <div class="sm:col-span-3">
          <p class="label">Extra query parameters</p>
          <app-map-editor [target]="s" key="query" addLabel="Add parameter" />
        </div>
        @if (pagination()['type'] === 'page' || pagination()['type'] === 'offset') {
          <p class="hint sm:col-span-3">
            A page shorter than the page size is treated as the last one — keep the page size at or
            below the API's maximum.
          </p>
        }
      }
    </div>
  `,
})
export class SourceEditor {
  readonly src = input.required<Doc>();
  readonly connections = input<Connection[]>([]);
  readonly list = list;
  readonly usable = computed(() =>
    this.connections().filter((c) =>
      this.src()['type'] === 'rest' ? c.type === 'http' : c.type !== 'http',
    ),
  );

  /** The pagination block, created on first use. */
  pagination(): Doc {
    const s = this.src();
    s['pagination'] ??= { type: 'none' };
    return s['pagination'];
  }

  changeType(type: string): void {
    const s = this.src();
    for (const k of Object.keys(s)) delete s[k];
    Object.assign(s, newSource(type));
  }

  split(e: Event): string[] {
    return splitList((e.target as HTMLInputElement).value);
  }
}

/** One transform of the chain. */
@Component({
  selector: 'app-transform-editor',
  imports: [FormsModule, MapEditor],
  template: `
    @let t = tf();
    <div class="grid gap-4 sm:grid-cols-3">
      <div>
        <label class="label">Transform</label>
        <select
          class="input"
          [ngModel]="t['type']"
          (ngModelChange)="changeType($event)"
          [ngModelOptions]="{ standalone: true }"
        >
          @for (type of types; track type) {
            <option [value]="type">{{ type }}</option>
          }
        </select>
      </div>
      @switch (t['type']) {
        @case ('select') {
          <div class="sm:col-span-2">
            <label class="label">Keep only these fields (or use “exclude” in YAML)</label>
            <input
              class="input font-mono"
              [value]="list(t['fields'])"
              (change)="t['fields'] = split($event)"
              placeholder="id, name, amount"
            />
          </div>
        }
        @case ('rename') {
          <div class="sm:col-span-3">
            <app-map-editor
              [target]="t"
              key="mapping"
              keyLabel="from"
              valueLabel="to"
              addLabel="Add rename"
            />
          </div>
        }
        @case ('filter') {
          <div>
            <label class="label">Match</label>
            <select
              class="input"
              [ngModel]="t['mode'] ?? 'all'"
              (ngModelChange)="t['mode'] = $event"
              [ngModelOptions]="{ standalone: true }"
            >
              <option value="all">all rules</option>
              <option value="any">any rule</option>
            </select>
          </div>
          <div>
            <label class="label">Matching records are</label>
            <select
              class="input"
              [ngModel]="t['action'] ?? 'keep'"
              (ngModelChange)="t['action'] = $event"
              [ngModelOptions]="{ standalone: true }"
            >
              <option value="keep">kept</option>
              <option value="drop">dropped</option>
            </select>
          </div>
          <div class="sm:col-span-3 space-y-2">
            @for (rule of rules(); track $index) {
              <div class="flex gap-2">
                <input
                  class="input font-mono"
                  placeholder="field"
                  [(ngModel)]="rule['field']"
                  [ngModelOptions]="{ standalone: true }"
                />
                <select
                  class="input max-w-36"
                  [(ngModel)]="rule['op']"
                  [ngModelOptions]="{ standalone: true }"
                >
                  @for (op of ops; track op) {
                    <option [value]="op">{{ op }}</option>
                  }
                </select>
                @if (rule['op'] === 'in' || rule['op'] === 'not_in') {
                  <input
                    class="input font-mono"
                    placeholder="a, b, c"
                    [value]="list(rule['values'])"
                    (change)="setValues(rule, $event)"
                  />
                } @else if (!noValue(rule['op'])) {
                  <input
                    class="input font-mono"
                    placeholder="value"
                    [value]="rule['value'] ?? ''"
                    (change)="rule['value'] = parse($event)"
                  />
                }
                <button class="btn btn-sm" type="button" (click)="rules().splice($index, 1)">
                  Remove
                </button>
              </div>
            }
            <button
              class="btn btn-sm"
              type="button"
              (click)="rules().push({ field: '', op: 'eq', value: '' })"
            >
              Add rule
            </button>
            <p class="hint">
              In incremental syncs only filter on fields that never change after insert; filter
              mutable fields in a destination view.
            </p>
          </div>
        }
        @case ('cast') {
          <div>
            <label class="label">On a value that cannot be cast</label>
            <select
              class="input"
              [ngModel]="t['on_error'] ?? 'fail'"
              (ngModelChange)="t['on_error'] = $event"
              [ngModelOptions]="{ standalone: true }"
            >
              <option value="fail">fail the run</option>
              <option value="null">set null / default</option>
              <option value="skip">skip the record</option>
            </select>
          </div>
          <div class="sm:col-span-3 space-y-2">
            @for (c of casts(); track $index) {
              <div class="flex gap-2">
                <input
                  class="input font-mono"
                  placeholder="field"
                  [ngModel]="c.field"
                  (ngModelChange)="c.field = $event; syncCasts()"
                  [ngModelOptions]="{ standalone: true }"
                />
                <select
                  class="input max-w-32"
                  [ngModel]="c.type"
                  (ngModelChange)="c.type = $event; syncCasts()"
                  [ngModelOptions]="{ standalone: true }"
                >
                  @for (ct of castTypes; track ct) {
                    <option [value]="ct">{{ ct }}</option>
                  }
                </select>
                <input
                  class="input font-mono"
                  placeholder="default (optional)"
                  [ngModel]="c.default"
                  (ngModelChange)="c.default = $event; syncCasts()"
                  [ngModelOptions]="{ standalone: true }"
                />
                @if (c.type === 'time') {
                  <input
                    class="input font-mono"
                    placeholder="layout / unix / unix_ms"
                    [ngModel]="c.layout"
                    (ngModelChange)="c.layout = $event; syncCasts()"
                    [ngModelOptions]="{ standalone: true }"
                  />
                }
                <button class="btn btn-sm" type="button" (click)="removeCast($index)">
                  Remove
                </button>
              </div>
            }
            <button class="btn btn-sm" type="button" (click)="addCast()">Add field</button>
          </div>
        }
        @case ('mask') {
          <div>
            <label class="label">Strategy</label>
            <select
              class="input"
              [ngModel]="t['strategy'] ?? 'redact'"
              (ngModelChange)="t['strategy'] = $event"
              [ngModelOptions]="{ standalone: true }"
            >
              <option value="redact">redact</option>
              <option value="hash">hash (HMAC-SHA256)</option>
              <option value="partial">partial (keep last N)</option>
            </select>
          </div>
          <div>
            <label class="label">Fields</label>
            <input
              class="input font-mono"
              [value]="list(t['fields'])"
              (change)="t['fields'] = split($event)"
              placeholder="email, phone"
            />
          </div>
          @if (t['strategy'] === 'hash') {
            <div class="sm:col-span-3">
              <label class="label">Salt</label>
              <input
                class="input font-mono"
                [(ngModel)]="t['salt']"
                [ngModelOptions]="{ standalone: true }"
                [placeholder]="saltExample"
              />
              <p class="hint">
                Store the salt under Secrets and reference it as <code>{{ saltExample }}</code>
                (literal salts are rejected). Without a salt, low-entropy values (emails, phones)
                can be brute-forced from their hash.
              </p>
            </div>
          }
          @if (t['strategy'] === 'partial') {
            <div>
              <label class="label">Keep last</label
              ><input
                class="input"
                type="number"
                min="1"
                [(ngModel)]="t['keep_last']"
                [ngModelOptions]="{ standalone: true }"
                placeholder="4"
              />
            </div>
          }
        }
      }
    </div>
  `,
})
export class TransformEditor {
  readonly tf = input.required<Doc>();
  readonly saltExample = '${secret:pii-salt}';
  readonly types = TRANSFORM_TYPES;
  readonly ops = FILTER_OPS;
  readonly castTypes = CAST_TYPES;
  readonly list = list;
  readonly casts = signal<{ field: string; type: string; default: string; layout: string }[]>([]);

  constructor() {
    effect(() => {
      const t = this.tf();
      if (t['type'] === 'cast') {
        this.casts.set(
          Object.entries((t['fields'] ?? {}) as Record<string, any>).map(([field, spec]) => ({
            field,
            type: spec?.type ?? 'string',
            default: spec?.default === undefined ? '' : String(spec.default),
            layout: spec?.layout ?? '',
          })),
        );
      }
    });
  }

  rules(): Doc[] {
    const t = this.tf();
    t['rules'] ??= [];
    return t['rules'];
  }

  changeType(type: string): void {
    const t = this.tf();
    for (const k of Object.keys(t)) delete t[k];
    Object.assign(t, newTransform(type));
    if (type === 'cast') this.casts.set([]);
  }

  noValue(op: string): boolean {
    return ['exists', 'not_exists', 'is_null', 'not_null'].includes(op);
  }

  setValues(rule: Doc, e: Event): void {
    rule['values'] = splitList((e.target as HTMLInputElement).value).map((v) => scalar(v));
    delete rule['value'];
  }

  parse(e: Event): unknown {
    return scalar((e.target as HTMLInputElement).value);
  }

  split(e: Event): string[] {
    return splitList((e.target as HTMLInputElement).value);
  }

  addCast(): void {
    this.casts.update((c) => [...c, { field: '', type: 'string', default: '', layout: '' }]);
  }

  removeCast(i: number): void {
    this.casts.update((c) => c.filter((_, j) => j !== i));
    this.syncCasts();
  }

  syncCasts(): void {
    const fields: Record<string, Doc> = {};
    for (const c of this.casts()) {
      if (!c.field.trim()) continue;
      const spec: Doc = { type: c.type };
      if (c.default !== '') spec['default'] = scalar(c.default);
      if (c.type === 'time' && c.layout) spec['layout'] = c.layout;
      fields[c.field.trim()] = spec;
    }
    this.tf()['fields'] = fields;
  }
}

/** Destination settings for the rdbms destination. */
@Component({
  selector: 'app-destination-editor',
  imports: [FormsModule, MapEditor],
  template: `
    @let d = dst();
    <div class="grid gap-4 sm:grid-cols-3">
      <div>
        <label class="label" for="d-conn">Connection</label>
        <select
          class="input"
          id="d-conn"
          [(ngModel)]="d['connection']"
          [ngModelOptions]="{ standalone: true }"
        >
          <option value="">— choose —</option>
          @for (c of sql(); track c.name) {
            <option [value]="c.name">{{ c.name }} ({{ c.type }})</option>
          }
        </select>
      </div>
      <div>
        <label class="label" for="d-table">Table</label
        ><input
          class="input font-mono"
          id="d-table"
          [(ngModel)]="d['table']"
          [ngModelOptions]="{ standalone: true }"
          placeholder="analytics.orders"
        />
      </div>
      <div>
        <label class="label" for="d-mode">Write mode</label>
        <select
          class="input"
          id="d-mode"
          [(ngModel)]="d['mode']"
          [ngModelOptions]="{ standalone: true }"
        >
          <option value="upsert">upsert (recommended)</option>
          <option value="insert_ignore">insert, ignore existing</option>
          <option value="insert">insert (not replay-safe)</option>
        </select>
      </div>
      <div class="sm:col-span-3">
        <p class="label">Column mapping (destination column ← record field)</p>
        <app-map-editor
          [target]="d"
          key="columns"
          keyLabel="column"
          valueLabel="field"
          arrow="←"
          addLabel="Add column"
        />
      </div>
      <div>
        <label class="label" for="d-keys">Conflict keys</label>
        <input
          class="input font-mono"
          id="d-keys"
          [value]="list(d['conflict_keys'])"
          (change)="d['conflict_keys'] = split($event)"
          placeholder="order_id"
        />
        <p class="hint">Destination columns with a unique constraint.</p>
      </div>
      <div>
        <label class="label" for="d-ver">Version column</label>
        <input
          class="input font-mono"
          id="d-ver"
          [(ngModel)]="d['version_column']"
          [ngModelOptions]="{ standalone: true }"
          placeholder="source_updated_at"
        />
        <p class="hint">Older versions never overwrite newer rows.</p>
      </div>
      <div>
        <label class="label" for="d-rk">Run key column</label
        ><input
          class="input font-mono"
          id="d-rk"
          [(ngModel)]="d['run_key_column']"
          [ngModelOptions]="{ standalone: true }"
          placeholder="etl_run_key (optional)"
        />
      </div>
    </div>
  `,
})
export class DestinationEditor {
  readonly dst = input.required<Doc>();
  readonly connections = input<Connection[]>([]);
  readonly list = list;
  /** Destinations can only use writable database connections. */
  readonly sql = computed(() => this.connections().filter((c) => c.type !== 'http' && !c.readOnly));

  split(e: Event): string[] {
    return splitList((e.target as HTMLInputElement).value);
  }
}
