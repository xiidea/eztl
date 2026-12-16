import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { LocalUser, Role } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';
import { ConfirmButton } from '../../shared/confirm-button';
import { relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';

const ROLES: Role[] = ['SUPER_ADMIN', 'ADMIN', 'OPERATOR', 'READ_ONLY'];

/** Local accounts (SUPER_ADMIN only). Federated users are managed in the identity provider. */
@Component({
  selector: 'app-user-list',
  imports: [FormsModule, ConfirmButton],
  template: `
    <header class="mb-6 flex items-end justify-between">
      <div>
        <h1>Local users</h1>
        <p class="muted">
          Accounts held by Easy ETL itself. New accounts and resets must choose their own password
          at first sign-in.
        </p>
      </div>
      <button class="btn btn-primary" type="button" (click)="startCreate()">New user</button>
    </header>

    @if (form(); as f) {
      <form class="card card-body mb-6 grid gap-4 sm:grid-cols-4" (ngSubmit)="save()">
        <div>
          <label class="label">Username</label
          ><input class="input" name="u" [(ngModel)]="f.username" [disabled]="!!f.id" />
        </div>
        <div>
          <label class="label">Display name</label
          ><input class="input" name="d" [(ngModel)]="f.displayName" />
        </div>
        <div>
          <label class="label">Email</label><input class="input" name="e" [(ngModel)]="f.email" />
        </div>
        @if (!f.id) {
          <div>
            <label class="label">Initial password</label
            ><input
              class="input"
              name="p"
              type="password"
              autocomplete="new-password"
              [(ngModel)]="f.password"
            />
            <p class="hint">12+ characters.</p>
          </div>
        }
        <div class="sm:col-span-3">
          <p class="label">Roles</p>
          <div class="flex flex-wrap gap-4">
            @for (r of roles; track r) {
              <label class="inline-flex items-center gap-1.5"
                ><input
                  type="checkbox"
                  class="accent-accent"
                  [checked]="f.roles.includes(r)"
                  (change)="toggleRole(f, r)"
                />
                {{ r }}</label
              >
            }
          </div>
          <p class="hint">READ_ONLY caps every other role at view-only.</p>
        </div>
        <label class="inline-flex items-center gap-1.5 self-end"
          ><input type="checkbox" class="accent-accent" name="en" [(ngModel)]="f.enabled" />
          Enabled</label
        >
        <div class="flex gap-2 sm:col-span-4">
          <button class="btn btn-primary" type="submit">Save</button>
          <button class="btn" type="button" (click)="form.set(null)">Cancel</button>
        </div>
      </form>
    }

    @if (reset(); as r) {
      <form class="card card-body mb-6 flex items-end gap-3" (ngSubmit)="doReset()">
        <div class="flex-1">
          <label class="label">New temporary password for {{ r.username }}</label
          ><input
            class="input"
            name="rp"
            type="password"
            autocomplete="new-password"
            [(ngModel)]="resetPassword"
          />
        </div>
        <button class="btn btn-primary" type="submit">Reset</button>
        <button class="btn" type="button" (click)="reset.set(null)">Cancel</button>
      </form>
    }

    <section class="card overflow-hidden">
      <table class="table">
        <thead>
          <tr>
            <th>User</th>
            <th>Roles</th>
            <th>Status</th>
            <th>Updated</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          @for (u of users(); track u.id) {
            <tr>
              <td>
                <span class="font-medium">{{ u.username }}</span>
                @if (u.displayName) {
                  <span class="muted"> · {{ u.displayName }}</span>
                }
              </td>
              <td>
                @for (r of u.roles; track r) {
                  <span class="pill pill-muted mr-1">{{ r }}</span>
                }
              </td>
              <td>
                <span class="pill" [class.pill-ok]="u.enabled" [class.pill-muted]="!u.enabled">{{
                  u.enabled ? 'enabled' : 'disabled'
                }}</span>
                @if (u.mustChangePassword) {
                  <span class="pill pill-warn ml-1">must change password</span>
                }
              </td>
              <td class="muted">{{ rel(u.updatedAt) }}</td>
              <td class="text-right whitespace-nowrap">
                <span class="inline-flex gap-1.5">
                  <button class="btn btn-sm" type="button" (click)="edit(u)">Edit</button>
                  @if (u.id !== auth.localUserId()) {
                    <button class="btn btn-sm" type="button" (click)="reset.set(u)">
                      Reset password
                    </button>
                    <app-confirm-button
                      label="Delete"
                      [question]="'Delete ' + u.username + '?'"
                      (confirmed)="remove(u)"
                    />
                  }
                </span>
              </td>
            </tr>
          }
        </tbody>
      </table>
    </section>
  `,
})
export class UserList {
  readonly auth = inject(AuthService);
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly users = signal<LocalUser[]>([]);
  readonly form = signal<(Partial<LocalUser> & { password?: string; roles: Role[] }) | null>(null);
  readonly reset = signal<LocalUser | null>(null);
  readonly roles = ROLES;
  resetPassword = '';
  readonly rel = (iso?: string) => relativeTime(iso);

  constructor() {
    this.load();
  }

  load(): void {
    this.api
      .get<LocalUser[]>('/local-users')
      .subscribe({ next: (u) => this.users.set(u), error: (e) => this.notifications.problem(e) });
  }

  startCreate(): void {
    this.form.set({
      username: '',
      displayName: '',
      email: '',
      password: '',
      roles: ['READ_ONLY'],
      enabled: true,
    });
  }

  edit(u: LocalUser): void {
    this.form.set({ ...u, roles: [...u.roles] });
  }

  toggleRole(f: { roles: Role[] }, r: Role): void {
    f.roles = f.roles.includes(r) ? f.roles.filter((x) => x !== r) : [...f.roles, r];
  }

  async save(): Promise<void> {
    const f = this.form()!;
    try {
      if (f.id) {
        await firstValueFrom(
          this.api.put(`/local-users/${f.id}`, {
            displayName: f.displayName,
            email: f.email,
            roles: f.roles,
            enabled: f.enabled,
          }),
        );
      } else {
        await firstValueFrom(this.api.post('/local-users', f));
      }
      this.notifications.success(`Saved ${f.username}`);
      this.form.set(null);
      this.load();
    } catch (e) {
      this.notifications.problem(e);
    }
  }

  async doReset(): Promise<void> {
    const u = this.reset()!;
    try {
      await firstValueFrom(
        this.api.put(`/local-users/${u.id}/password`, { newPassword: this.resetPassword }),
      );
      this.notifications.success(
        `Password reset for ${u.username}`,
        'They must choose a new one at next sign-in; their sessions were ended.',
      );
      this.reset.set(null);
      this.resetPassword = '';
      this.load();
    } catch (e) {
      this.notifications.problem(e);
    }
  }

  async remove(u: LocalUser): Promise<void> {
    try {
      await firstValueFrom(this.api.delete(`/local-users/${u.id}`));
      this.notifications.success(`Deleted ${u.username}`);
      this.load();
    } catch (e) {
      this.notifications.problem(e);
    }
  }
}
