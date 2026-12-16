import { Component, computed, input } from '@angular/core';

const TONE: Record<string, string> = {
  succeeded: 'pill-ok',
  done: 'pill-ok',
  running: 'pill-info',
  claimed: 'pill-info',
  pending: 'pill-muted',
  interrupted: 'pill-warn',
  expired: 'pill-warn',
  failed: 'pill-danger',
  enabled: 'pill-ok',
  disabled: 'pill-muted',
  live: 'pill-ok',
  stale: 'pill-warn',
};

/** A run/request/pipeline state rendered with its state colour. */
@Component({
  selector: 'app-status',
  template: `<span class="pill" [class]="tone()">{{ label() || value() || '—' }}</span>`,
})
export class StatusPill {
  readonly value = input<string | null | undefined>();
  readonly label = input<string>();
  readonly tone = computed(() => 'pill ' + (TONE[this.value() ?? ''] ?? 'pill-muted'));
}
