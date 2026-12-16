import { HttpErrorResponse } from '@angular/common/http';
import { Component, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { AuthService } from '../../core/auth/auth.service';

/**
 * The sign-in screen. Which methods appear is the server's decision (/auth/methods): a form for a
 * disabled method would always fail with nothing on screen to explain why.
 */
@Component({
  selector: 'app-sign-in',
  imports: [FormsModule],
  template: `
    <div class="card w-full max-w-sm">
      <div class="card-body space-y-5">
        <div class="space-y-2 text-center">
          <span class="mark size-9!" aria-hidden="true"></span>
          <h1>Easy ETL</h1>
          <p class="muted">Pipelines, connections and runs across your workers.</p>
        </div>
        @if (auth.methods().localEnabled) {
          <form class="space-y-3" (ngSubmit)="submit()">
            <div>
              <label class="label" for="signin-username">Username</label>
              <input
                class="input"
                id="signin-username"
                name="username"
                autocomplete="username"
                autofocus
                [ngModel]="username()"
                (ngModelChange)="username.set($event)"
              />
            </div>
            <div>
              <label class="label" for="signin-password">Password</label>
              <input
                class="input"
                id="signin-password"
                name="password"
                type="password"
                autocomplete="current-password"
                [ngModel]="password()"
                (ngModelChange)="password.set($event)"
              />
            </div>
            @if (error()) {
              <p class="field-error" role="alert">{{ error() }}</p>
            }
            <button
              class="btn btn-primary w-full"
              type="submit"
              [disabled]="submitting() || !username().trim() || !password()"
            >
              {{ submitting() ? 'Signing in…' : 'Sign in' }}
            </button>
          </form>
        }
        @if (auth.methods().localEnabled && auth.methods().oidcEnabled) {
          <div class="flex items-center gap-3 text-ink-3">
            <span class="h-px flex-1 bg-rule"></span>or<span class="h-px flex-1 bg-rule"></span>
          </div>
        }
        @if (auth.methods().oidcEnabled) {
          <button class="btn w-full" type="button" (click)="auth.login()">
            Sign in with your organisation account
          </button>
        }
        @if (!auth.methods().localEnabled && !auth.methods().oidcEnabled) {
          <p class="field-error" role="alert">
            No sign-in method is available. The admin API may be starting, or unreachable.
          </p>
        }
      </div>
    </div>
  `,
})
export class SignIn {
  readonly auth = inject(AuthService);
  readonly username = signal('');
  readonly password = signal('');
  readonly submitting = signal(false);
  readonly error = signal<string | null>(null);

  async submit(): Promise<void> {
    if (this.submitting()) return;
    this.submitting.set(true);
    this.error.set(null);
    try {
      await this.auth.loginLocal(this.username().trim(), this.password());
    } catch (failure) {
      this.error.set(describe(failure));
      this.password.set('');
    } finally {
      this.submitting.set(false);
    }
  }
}

/**
 * The 401 text is the server's single message for every rejection (wrong password, unknown or
 * disabled account): telling them apart would turn the form into an account enumerator.
 */
export function describe(failure: unknown): string {
  if (!(failure instanceof HttpErrorResponse)) return 'Sign-in failed.';
  if (failure.status === 401) return 'Incorrect username or password.';
  if (failure.status === 429) return 'Too many sign-in attempts. Wait a minute and try again.';
  if (failure.status === 0) return 'Cannot reach the admin API.';
  return failure.error?.detail ?? 'Sign-in failed.';
}
