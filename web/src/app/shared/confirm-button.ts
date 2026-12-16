import { Component, input, output, signal } from '@angular/core';

/**
 * A destructive action that asks once inline ("Delete?" → "Confirm") instead of a browser
 * dialog. The second click must come within a few seconds.
 */
@Component({
  selector: 'app-confirm-button',
  template: `
    @if (armed()) {
      <span class="inline-flex items-center gap-1">
        <span class="text-[12.5px] text-ink-2">{{ question() }}</span>
        <button
          class="btn btn-sm btn-danger"
          type="button"
          [disabled]="disabled()"
          (click)="confirm()"
        >
          Confirm
        </button>
        <button class="btn btn-sm" type="button" (click)="armed.set(false)">Cancel</button>
      </span>
    } @else {
      <button
        class="btn btn-sm"
        [class.btn-danger]="danger()"
        type="button"
        [disabled]="disabled()"
        (click)="arm()"
      >
        {{ label() }}
      </button>
    }
  `,
})
export class ConfirmButton {
  readonly label = input.required<string>();
  readonly question = input('Are you sure?');
  readonly danger = input(true);
  readonly disabled = input(false);
  readonly confirmed = output<void>();
  readonly armed = signal(false);
  private timer?: ReturnType<typeof setTimeout>;

  arm(): void {
    this.armed.set(true);
    clearTimeout(this.timer);
    this.timer = setTimeout(() => this.armed.set(false), 6000);
  }

  confirm(): void {
    clearTimeout(this.timer);
    this.armed.set(false);
    this.confirmed.emit();
  }
}
