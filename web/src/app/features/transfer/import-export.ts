import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { ImportResult, Problem } from '../../core/api/models';
import { Notifications } from '../../shared/notifications';

@Component({
  selector: 'app-import-export',
  imports: [FormsModule],
  template: `
    <header class="mb-6">
      <h1>Import / export</h1>
      <p class="muted">
        Move definitions between environments or keep them in Git. Secrets are never exported.
      </p>
    </header>
    <div class="grid gap-6 lg:grid-cols-2">
      <section class="card card-body space-y-3">
        <h2>Export</h2>
        <p class="text-ink-2">
          Downloads every database-managed connection and pipeline as YAML. Re-importing into the
          same database keeps stored secrets; for a fresh one, add them back as
          <code>{{ envExample }}</code> references and use <code>eztl import</code>.
        </p>
        <button class="btn btn-primary" type="button" (click)="download()">Download YAML</button>
      </section>
      <section class="card card-body space-y-3">
        <h2>Import</h2>
        <p class="text-ink-2">
          Paste a worker config file or an export. Connections are matched by name and pipelines by
          id; nothing is written unless everything validates.
        </p>
        <input type="file" accept=".yaml,.yml" (change)="loadFile($event)" />
        <textarea
          class="input h-64 font-mono text-[12.5px]"
          spellcheck="false"
          [(ngModel)]="text"
          placeholder="connections:&#10;  ...&#10;pipelines:&#10;  - id: ..."
        ></textarea>
        <div class="flex gap-2">
          <button class="btn" type="button" [disabled]="!text.trim() || busy()" (click)="run(true)">
            Dry run
          </button>
          <button
            class="btn btn-primary"
            type="button"
            [disabled]="!text.trim() || busy()"
            (click)="run(false)"
          >
            Import
          </button>
        </div>
      </section>
    </div>
    @if (result(); as r) {
      <section class="card card-body mt-6 space-y-2">
        <h2>{{ r.dryRun ? 'Dry run — nothing written' : 'Imported' }}</h2>
        <p><strong>Created:</strong> {{ (r.created ?? []).join(', ') || 'none' }}</p>
        <p><strong>Updated:</strong> {{ (r.updated ?? []).join(', ') || 'none' }}</p>
        @for (s of skipped(); track s[0]) {
          <p class="text-warn">Skipped {{ s[0] }}: {{ s[1] }}</p>
        }
      </section>
    }
  `,
})
export class ImportExport {
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  text = '';
  readonly envExample = '${ENV_VAR}';
  readonly busy = signal(false);
  readonly result = signal<ImportResult | null>(null);
  readonly skipped = () => Object.entries(this.result()?.skipped ?? {});

  async download(): Promise<void> {
    try {
      const yaml = await firstValueFrom(this.api.getText('/export'));
      const url = URL.createObjectURL(new Blob([yaml], { type: 'application/yaml' }));
      const a = document.createElement('a');
      a.href = url;
      a.download = 'eztl-definitions.yaml';
      a.click();
      URL.revokeObjectURL(url);
    } catch (e) {
      this.notifications.problem(e);
    }
  }

  async loadFile(e: Event): Promise<void> {
    const file = (e.target as HTMLInputElement).files?.[0];
    if (file) this.text = await file.text();
  }

  async run(dryRun: boolean): Promise<void> {
    this.busy.set(true);
    this.result.set(null);
    try {
      this.result.set(
        await firstValueFrom(this.api.postText<ImportResult>('/import', this.text, { dryRun })),
      );
      if (!dryRun)
        this.notifications.success('Import complete', 'Workers apply the changes within seconds.');
    } catch (e) {
      this.notifications.problem(e as Problem);
    } finally {
      this.busy.set(false);
    }
  }
}
