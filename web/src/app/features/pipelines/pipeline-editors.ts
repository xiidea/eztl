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
  toMultiTable,
  toSingleTable,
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
            [ngModel]="s['mode'] ?? 'keyset'"
            (ngModelChange)="s['mode'] = $event"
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

/** One destination table: column mapping, write mode, keys, and optional key/value attributes. */
@Component({
  selector: 'app-table-editor',
  imports: [FormsModule, MapEditor],
  template: `
    @let t = table();
    <div class="grid gap-4 sm:grid-cols-3">
      <label class="block">
        <span class="label">Table</span>
        <input
          class="input font-mono"
          [(ngModel)]="t['table']"
          [ngModelOptions]="{ standalone: true }"
          [placeholder]="attributes() ? 'identity.user_attribute' : 'analytics.orders'"
        />
      </label>
      <label class="block">
        <span class="label">Write mode</span>
        <select
          class="input"
          [ngModel]="t['mode'] ?? 'upsert'"
          (ngModelChange)="t['mode'] = $event"
          [ngModelOptions]="{ standalone: true }"
        >
          <option value="upsert">upsert (recommended)</option>
          <option value="insert_ignore">insert, ignore existing</option>
          <option value="insert">insert (not replay-safe)</option>
        </select>
      </label>
      <label class="flex items-end gap-2 pb-2">
        <input type="checkbox" [checked]="!!attributes()" (change)="toggleAttributes($event)" />
        <span>Key/value attributes (one row per attribute)</span>
      </label>
      <div class="sm:col-span-3">
        <p class="label">
          @if (attributes()) {
            Columns copied onto every attribute row (destination column ← record field)
          } @else {
            Column mapping (destination column ← record field)
          }
        </p>
        <app-map-editor
          [target]="t"
          key="columns"
          keyLabel="column"
          valueLabel="field"
          arrow="←"
          addLabel="Add column"
        />
      </div>
      <div class="sm:col-span-3">
        <p class="label">Static values (destination column ← value written on every row)</p>
        <app-map-editor
          [target]="t"
          key="values"
          keyLabel="column"
          valueLabel="value, e.g. STUDENT"
          arrow="←"
          addLabel="Add static value"
        />
        <p class="hint">
          For values the source doesn't carry, such as a tenant id or user type. Static columns can
          be conflict keys.
        </p>
      </div>
      @if (attributes(); as a) {
        <div class="sm:col-span-3">
          <p class="label">Attributes (attribute name ← record field)</p>
          <app-map-editor
            [target]="a"
            key="fields"
            keyLabel="attribute name"
            valueLabel="field"
            arrow="←"
            addLabel="Add attribute"
          />
        </div>
        <label class="block">
          <span class="label">Name column</span>
          <input
            class="input font-mono"
            [(ngModel)]="a['name_column']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="name"
          />
        </label>
        <label class="block">
          <span class="label">Value column</span>
          <input
            class="input font-mono"
            [(ngModel)]="a['value_column']"
            [ngModelOptions]="{ standalone: true }"
            placeholder="value"
          />
        </label>
        <label class="block">
          <span class="label">Null values</span>
          <select class="input" [(ngModel)]="a['nulls']" [ngModelOptions]="{ standalone: true }">
            <option [ngValue]="undefined">write NULL (clears the attribute)</option>
            <option value="skip">skip (keep the previous value)</option>
          </select>
        </label>
      }
      <label class="block">
        <span class="label">Conflict keys</span>
        <input
          class="input font-mono"
          [value]="list(t['conflict_keys'])"
          (change)="t['conflict_keys'] = split($event)"
          [placeholder]="attributes() ? 'username, name' : 'order_id'"
        />
        <span class="hint block">
          Destination columns with a unique constraint{{
            attributes() ? ', including the name column' : ''
          }}.
        </span>
      </label>
      <label class="block">
        <span class="label">Version column</span>
        <input
          class="input font-mono"
          [(ngModel)]="t['version_column']"
          [ngModelOptions]="{ standalone: true }"
          placeholder="source_updated_at"
        />
        <span class="hint block">Older versions never overwrite newer rows.</span>
      </label>
      <label class="block">
        <span class="label">Run key column</span>
        <input
          class="input font-mono"
          [(ngModel)]="t['run_key_column']"
          [ngModelOptions]="{ standalone: true }"
          placeholder="etl_run_key (optional)"
        />
      </label>
    </div>
  `,
})
export class TableEditor {
  readonly table = input.required<Doc>();
  readonly list = list;
  /** Bumped when the attributes block is added or removed (the table is a plain object). */
  private readonly refresh = signal(0);

  /** The attributes block, with a list of fields normalised to a name ← field map. */
  readonly attributes = computed<Doc | undefined>(() => {
    this.refresh();
    const a = this.table()['attributes'];
    if (a && Array.isArray(a['fields'])) {
      a['fields'] = Object.fromEntries(a['fields'].map((f: string) => [f, f]));
    }
    return a;
  });

  split(e: Event): string[] {
    return splitList((e.target as HTMLInputElement).value);
  }

  toggleAttributes(e: Event): void {
    const t = this.table();
    if ((e.target as HTMLInputElement).checked) {
      t['attributes'] = { fields: {} };
      const keys: string[] = t['conflict_keys'] ?? [];
      if (!keys.includes('name')) t['conflict_keys'] = [...keys, 'name'];
    } else {
      delete t['attributes'];
    }
    this.refresh.update((n) => n + 1);
  }
}

/** Destination settings for the rdbms destination: one table, or several in one transaction. */
@Component({
  selector: 'app-destination-editor',
  imports: [FormsModule, TableEditor],
  template: `
    @let d = dst();
    <div class="grid gap-4 sm:grid-cols-3">
      <label class="block">
        <span class="label">Connection</span>
        <select class="input" [(ngModel)]="d['connection']" [ngModelOptions]="{ standalone: true }">
          <option value="">— choose —</option>
          @for (c of sql(); track c.name) {
            <option [value]="c.name">{{ c.name }} ({{ c.type }})</option>
          }
        </select>
      </label>
      <label class="block sm:col-span-2">
        <span class="label">Tables</span>
        <select
          class="input"
          [ngModel]="multi()"
          (ngModelChange)="setMulti($event)"
          [ngModelOptions]="{ standalone: true }"
        >
          <option [ngValue]="false">one table</option>
          <option [ngValue]="true">
            several tables, one transaction (e.g. entity + attributes)
          </option>
        </select>
      </label>
    </div>
    @if (multi()) {
      <p class="hint mt-3">
        Every batch is written to each table in this order, in one transaction. List parent tables
        first so foreign keys are satisfied.
      </p>
      @for (t of tables(); track $index) {
        <div class="mt-4 rounded-lg border border-line p-4">
          <div class="mb-3 flex items-center gap-2">
            <h3 class="font-medium">Table {{ $index + 1 }}</h3>
            <span class="flex-1"></span>
            <button class="btn btn-sm" type="button" [disabled]="$first" (click)="move($index, -1)">
              Up
            </button>
            <button class="btn btn-sm" type="button" [disabled]="$last" (click)="move($index, 1)">
              Down
            </button>
            <button class="btn btn-sm" type="button" (click)="remove($index)">Remove</button>
          </div>
          <app-table-editor [table]="t" />
        </div>
      }
      <button class="btn btn-sm mt-4" type="button" (click)="add()">Add table</button>
    } @else {
      <div class="mt-4"><app-table-editor [table]="d" /></div>
    }
  `,
})
export class DestinationEditor {
  readonly dst = input.required<Doc>();
  readonly connections = input<Connection[]>([]);
  /** Destinations can only use writable database connections. */
  readonly sql = computed(() => this.connections().filter((c) => c.type !== 'http' && !c.readOnly));
  private readonly version = signal(0);
  readonly multi = computed(() => (this.version(), Array.isArray(this.dst()['tables'])));
  readonly tables = computed<Doc[]>(() => (this.version(), this.dst()['tables'] ?? []));

  setMulti(on: boolean): void {
    if (on) toMultiTable(this.dst());
    else toSingleTable(this.dst());
    this.version.update((n) => n + 1);
  }

  add(): void {
    this.dst()['tables'].push({ columns: {}, conflict_keys: [] });
    this.version.update((n) => n + 1);
  }

  remove(i: number): void {
    this.dst()['tables'].splice(i, 1);
    this.version.update((n) => n + 1);
  }

  move(i: number, by: number): void {
    const t: Doc[] = this.dst()['tables'];
    [t[i], t[i + by]] = [t[i + by], t[i]];
    this.version.update((n) => n + 1);
  }
}
