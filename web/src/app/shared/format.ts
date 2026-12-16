import { signal } from '@angular/core';

/** Formatting helpers shared by the pages. */

/**
 * A coarse shared clock. Templates read it (via relativeTime) instead of Date.now(), so a value
 * is stable within one change-detection pass and pages re-render as time passes.
 */
const clock = signal(Date.now());
if (typeof window !== 'undefined') {
  setInterval(() => clock.set(Date.now()), 5000);
}

export function relativeTime(iso?: string | null, now = clock()): string {
  if (!iso) return '—';
  const diff = new Date(iso).getTime() - now;
  const abs = Math.abs(diff);
  const units: [number, Intl.RelativeTimeFormatUnit][] = [
    [86_400_000, 'day'],
    [3_600_000, 'hour'],
    [60_000, 'minute'],
    [1000, 'second'],
  ];
  const fmt = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
  for (const [ms, unit] of units) {
    if (abs >= ms || unit === 'second') {
      return fmt.format(Math.round(diff / ms), unit);
    }
  }
  return '—';
}

export function dateTime(iso?: string | null): string {
  if (!iso) return '—';
  return new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'medium' });
}

export function duration(ms?: number | null): string {
  if (ms === undefined || ms === null) return '—';
  if (ms < 1000) return `${ms} ms`;
  const s = ms / 1000;
  if (s < 60) return `${s.toFixed(1)} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${Math.round(s % 60)}s`;
  return `${Math.floor(m / 60)}h ${m % 60}m`;
}

export function count(n?: number | null): string {
  return n === undefined || n === null ? '—' : new Intl.NumberFormat().format(n);
}

/** Splits "a, b ,c" into ['a','b','c'] (empty entries dropped). */
export function splitList(value: string): string[] {
  return value
    .split(',')
    .map((v) => v.trim())
    .filter((v) => v.length > 0);
}
