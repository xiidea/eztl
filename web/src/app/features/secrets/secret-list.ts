import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { NamedSecret } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';
import { ConfirmButton } from '../../shared/confirm-button';
import { relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';

interface SecretForm {
  name: string;
  description: string;
  value: string;
  version?: number;
}

/**
 * Named secrets: values referenced from pipeline specs as ${secret:name} (e.g. a hashing salt).
 * Values are write-only: they can be set and rotated, never read back.
 */
@Component({
  selector: 'app-secret-list',
  imports: [FormsModule, RouterLink, ConfirmButton],
  template: `
    <header class="mb-6 flex items-end justify-between">
      <div>
        <h1>Secrets</h1>
        <p class="muted">
          Encrypted values referenced from pipelines as <code>{{ example }}</code>. They can be set
          and rotated, never read back. Connection credentials live on the connection itself.
        </p>
      </div>
      @if (auth.canManage()) {
        <button
          class="btn btn-primary"
          type="button"
          (click)="form.set({ name: '', description: '', value: '' })"
        >
          New secret
        </button>
      }
    </header>

    @if (form(); as f) {
      <form class="card card-body mb-6 grid gap-4 sm:grid-cols-3" (ngSubmit)="save(f)">
        <div>
          <label class="label" for="s-name">Name</label>
          <input
            class="input font-mono"
            id="s-name"
            name="name"
            [(ngModel)]="f.name"
            [disabled]="!!f.version"
            placeholder="pii-salt"
          />
        </div>
        <div class="sm:col-span-2">
          <label class="label" for="s-desc">Description</label>
          <input class="input" id="s-desc" name="description" [(ngModel)]="f.description" />
        </div>
        <div class="sm:col-span-3">
          <label class="label" for="s-value">{{
            f.version ? 'New value (leave blank to keep the current one)' : 'Value'
          }}</label>
          <input
            class="input font-mono"
            id="s-value"
            name="value"
            type="password"
            autocomplete="off"
            [(ngModel)]="f.value"
          />
          @if (f.version) {
            <p class="hint">
              Rotating takes effect on every worker within seconds; pipelines using it are reloaded.
            </p>
          }
        </div>
        <div class="flex gap-2 sm:col-span-3">
          <button class="btn btn-primary" type="submit" [disabled]="busy()">Save</button>
          <button class="btn" type="button" (click)="form.set(null)">Cancel</button>
        </div>
      </form>
    }

    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>Name</th>
            <th>Reference</th>
            <th>Used by</th>
            <th>Updated</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          @for (s of secrets(); track s.name) {
            <tr>
              <td>
                <span class="font-medium">{{ s.name }}</span>
                @if (s.description) {
                  <p class="text-[12.5px] text-ink-3">{{ s.description }}</p>
                }
              </td>
              <td>
                <code>{{ s.reference }}</code>
              </td>
              <td>
                @for (p of s.usedBy; track p) {
                  <a class="mr-2" [routerLink]="['/pipelines', p]">{{ p }}</a>
                } @empty {
                  <span class="muted">—</span>
                }
              </td>
              <td class="muted">v{{ s.version }} · {{ rel(s.updatedAt) }} by {{ s.updatedBy }}</td>
              <td class="text-right whitespace-nowrap">
                @if (auth.canManage()) {
                  <span class="inline-flex gap-1.5">
                    <button
                      class="btn btn-sm"
                      type="button"
                      (click)="
                        form.set({
                          name: s.name,
                          description: s.description,
                          value: '',
                          version: s.version,
                        })
                      "
                    >
                      Edit / rotate
                    </button>
                    <app-confirm-button
                      label="Delete"
                      [question]="'Delete ' + s.name + '?'"
                      [disabled]="s.usedBy.length > 0"
                      (confirmed)="remove(s)"
                    />
                  </span>
                }
              </td>
            </tr>
          } @empty {
            <tr>
              <td colspan="5" class="muted">No secrets yet.</td>
            </tr>
          }
        </tbody>
      </table>
    </section>
  `,
})
export class SecretList {
  readonly auth = inject(AuthService);
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly secrets = signal<NamedSecret[]>([]);
  readonly form = signal<SecretForm | null>(null);
  readonly busy = signal(false);
  readonly example = '${secret:name}';
  readonly rel = (iso?: string) => relativeTime(iso);

  constructor() {
    this.load();
  }

  load(): void {
    this.api.get<NamedSecret[]>('/secrets').subscribe({
      next: (s) => this.secrets.set(s),
      error: (e) => this.notifications.problem(e),
    });
  }

  async save(f: SecretForm): Promise<void> {
    this.busy.set(true);
    try {
      if (f.version) {
        await firstValueFrom(
          this.api.put(
            `/secrets/${f.name}`,
            { description: f.description, value: f.value },
            f.version,
          ),
        );
        this.notifications.success(f.value ? `Rotated ${f.name}` : `Updated ${f.name}`);
      } else {
        await firstValueFrom(this.api.post('/secrets', f));
        this.notifications.success(`Created ${f.name}`, `Reference it as \${secret:${f.name}}.`);
      }
      this.form.set(null);
      this.load();
    } catch (e) {
      this.notifications.problem(e);
    } finally {
      this.busy.set(false);
    }
  }

  async remove(s: NamedSecret): Promise<void> {
    try {
      await firstValueFrom(this.api.delete(`/secrets/${s.name}`, s.version));
      this.notifications.success(`Deleted ${s.name}`);
      this.load();
    } catch (e) {
      this.notifications.problem(e);
    }
  }
}
