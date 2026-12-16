import { Component, Injectable, inject, signal } from '@angular/core';
import { Problem } from '../core/api/models';

export interface Toast {
  id: number;
  tone: 'ok' | 'danger' | 'info';
  title: string;
  detail?: string;
  fields?: { field: string; message: string }[];
}

/**
 * Transient feedback. Errors are shown as the server described them (RFC 9457 title/detail
 * are written for people), with field errors listed individually.
 */
@Injectable({ providedIn: 'root' })
export class Notifications {
  private next = 1;
  readonly toasts = signal<Toast[]>([]);

  success(title: string, detail?: string): void {
    this.push({ tone: 'ok', title, detail });
  }

  info(title: string, detail?: string): void {
    this.push({ tone: 'info', title, detail });
  }

  problem(problem: Problem | unknown): void {
    const p = problem as Problem;
    this.push({
      tone: 'danger',
      title: p?.title ?? 'Request failed',
      detail: p?.detail,
      fields: p?.errors,
    });
  }

  dismiss(id: number): void {
    this.toasts.update((all) => all.filter((t) => t.id !== id));
  }

  private push(toast: Omit<Toast, 'id'>): void {
    const id = this.next++;
    this.toasts.update((all) => [...all, { ...toast, id }]);
    // Failures stay until dismissed: an error that vanishes before it is read is worse than none.
    if (toast.tone !== 'danger') {
      setTimeout(() => this.dismiss(id), 4000);
    }
  }
}

@Component({
  selector: 'app-toasts',
  template: `
    <div
      class="fixed right-4 bottom-4 z-50 flex max-w-[min(28rem,calc(100vw-2rem))] flex-col gap-2"
      role="status"
      aria-live="polite"
    >
      @for (toast of notifications.toasts(); track toast.id) {
        <div
          class="card border-l-4 px-4 py-3"
          [class.border-l-ok]="toast.tone === 'ok'"
          [class.border-l-danger]="toast.tone === 'danger'"
          [class.border-l-info]="toast.tone === 'info'"
        >
          <div class="flex items-start justify-between gap-3">
            <strong>{{ toast.title }}</strong>
            <button
              class="btn-ghost -mt-1 -mr-2 cursor-pointer px-2 text-ink-3"
              type="button"
              (click)="notifications.dismiss(toast.id)"
              aria-label="Dismiss"
            >
              ×
            </button>
          </div>
          @if (toast.detail) {
            <p class="mt-1 text-ink-2">{{ toast.detail }}</p>
          }
          @if (toast.fields?.length) {
            <ul class="mt-1 list-disc pl-5 text-ink-2">
              @for (f of toast.fields; track f.field + f.message) {
                <li>
                  @if (f.field) {
                    <code>{{ f.field }}</code>
                  }
                  {{ f.message }}
                </li>
              }
            </ul>
          }
        </div>
      }
    </div>
  `,
})
export class Toasts {
  readonly notifications = inject(Notifications);
}
