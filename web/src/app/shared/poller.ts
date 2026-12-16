import { DestroyRef, afterNextRender, inject } from '@angular/core';

/**
 * Calls `load` once the component has rendered (so route-bound inputs are set) and then every
 * `ms` while the page is open and the tab is visible. Status pages stay current without
 * hammering the API from background tabs.
 */
export function poll(load: () => void, ms = 10_000): void {
  const destroy = inject(DestroyRef);
  afterNextRender(() => load());
  const timer = setInterval(() => {
    if (document.visibilityState === 'visible') load();
  }, ms);
  destroy.onDestroy(() => clearInterval(timer));
}
