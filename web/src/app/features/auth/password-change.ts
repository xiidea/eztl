import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { Problem, Token } from '../../core/api/models';
import { AuthService } from '../../core/auth/auth.service';

/**
 * The screen an account is confined to until it replaces the password it was issued. The server
 * refuses every other request from such a token, so there is nothing else worth showing.
 */
@Component({
  selector: 'app-password-change',
  imports: [FormsModule],
  template: `
    <div class="card w-full max-w-sm">
      <div class="card-body space-y-4">
        <div class="space-y-1">
          <h1>Choose a new password</h1>
          <p class="muted">
            {{ auth.username() }} must replace the password it was given before the account can be
            used.
          </p>
        </div>
        <form class="space-y-3" (ngSubmit)="submit()">
          <div>
            <label class="label" for="pw-current">Current password</label>
            <input
              class="input"
              id="pw-current"
              name="current"
              type="password"
              autocomplete="current-password"
              autofocus
              [ngModel]="current()"
              (ngModelChange)="current.set($event)"
            />
          </div>
          <div>
            <label class="label" for="pw-new">New password</label>
            <input
              class="input"
              id="pw-new"
              name="next"
              type="password"
              autocomplete="new-password"
              [ngModel]="next()"
              (ngModelChange)="next.set($event)"
            />
            <p class="hint">
              At least {{ minimumLength }} characters, not containing your username.
            </p>
          </div>
          <div>
            <label class="label" for="pw-confirm">Repeat new password</label>
            <input
              class="input"
              id="pw-confirm"
              name="confirm"
              type="password"
              autocomplete="new-password"
              [ngModel]="confirm()"
              (ngModelChange)="confirm.set($event)"
            />
            @if (confirm() && confirm() !== next()) {
              <p class="field-error">The two entries do not match.</p>
            }
          </div>
          @if (error()) {
            <p class="field-error" role="alert">{{ error() }}</p>
          }
          <button
            class="btn btn-primary w-full"
            type="submit"
            [disabled]="submitting() || !valid()"
          >
            {{ submitting() ? 'Saving…' : 'Change password' }}
          </button>
          <button class="btn w-full" type="button" (click)="auth.logout()">Sign out</button>
        </form>
      </div>
    </div>
  `,
})
export class PasswordChange {
  /** Mirrors the server's rule so the obvious mistake is caught without a round trip. */
  readonly minimumLength = 12;
  readonly auth = inject(AuthService);
  private readonly api = inject(ApiService);
  readonly current = signal('');
  readonly next = signal('');
  readonly confirm = signal('');
  readonly submitting = signal(false);
  readonly error = signal<string | null>(null);

  valid(): boolean {
    return (
      this.current().length > 0 &&
      this.next().length >= this.minimumLength &&
      this.next() === this.confirm()
    );
  }

  async submit(): Promise<void> {
    const id = this.auth.localUserId();
    if (!id || this.submitting() || !this.valid()) return;
    this.submitting.set(true);
    this.error.set(null);
    try {
      const token = await firstValueFrom(
        this.api.put<Token>(`/local-users/${id}/password`, {
          currentPassword: this.current(),
          newPassword: this.next(),
        }),
      );
      // The change revoked every earlier token; the API returns a fresh one with the flag cleared.
      await this.auth.adoptLocalToken(token.accessToken);
    } catch (failure) {
      this.error.set((failure as Problem)?.detail ?? 'Could not change the password.');
      this.submitting.set(false);
    }
  }
}
