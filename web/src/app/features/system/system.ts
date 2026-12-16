/* eslint-disable @typescript-eslint/no-explicit-any */
import { Component, inject, signal } from '@angular/core';
import { JsonPipe } from '@angular/common';
import { environment } from '../../../environments/environment';
import { ApiService } from '../../core/api/api.service';
import { Instance } from '../../core/api/models';
import { relativeTime } from '../../shared/format';
import { Notifications } from '../../shared/notifications';
import { poll } from '../../shared/poller';
import { StatusPill } from '../../shared/status-pill';

@Component({
  selector: 'app-system',
  imports: [StatusPill, JsonPipe],
  template: `
    <header class="mb-6">
      <h1>System</h1>
      <p class="muted">
        Workers report a heartbeat every few seconds; one not seen for a minute is stale.
      </p>
    </header>
    <section class="card mb-6 overflow-hidden">
      <div class="card-head"><h2>Workers</h2></div>
      <table class="table">
        <thead>
          <tr>
            <th>Instance</th>
            <th>State</th>
            <th>Version</th>
            <th>Active runs</th>
            <th>Pipelines</th>
            <th>Definitions</th>
            <th>Resources</th>
            <th>Last seen</th>
          </tr>
        </thead>
        <tbody>
          @for (i of instances(); track i.instanceId) {
            <tr>
              <td class="font-mono text-[12.5px]">{{ i.instanceId }}</td>
              <td><app-status [value]="i.stale ? 'stale' : 'live'" /></td>
              <td>{{ i.version }}</td>
              <td>{{ i.activeRuns }} / {{ i.info['maxConcurrentRuns'] ?? '?' }}</td>
              <td>{{ (i.info['pipelines'] ?? []).length }}</td>
              <td>
                rev {{ i.revision }}
                @if (errorCount(i)) {
                  <span class="pill pill-danger ml-1" [title]="i.info['errors'] | json"
                    >{{ errorCount(i) }} skipped</span
                  >
                }
              </td>
              <td class="text-[12.5px] text-ink-2">
                {{ i.info['heapMB'] }} MiB · {{ i.info['goroutines'] }} goroutines ·
                {{ i.info['os'] }}/{{ i.info['arch'] }}
              </td>
              <td class="muted">{{ rel(i.lastSeen) }}</td>
            </tr>
          } @empty {
            <tr>
              <td colspan="8" class="muted">No worker has reported in the last 24 hours.</td>
            </tr>
          }
        </tbody>
      </table>
    </section>
    @if (info(); as s) {
      <div class="grid gap-6 lg:grid-cols-2">
        <section class="card card-body">
          <h2 class="mb-3">Admin API</h2>
          <dl class="kv">
            <dt>Version</dt>
            <dd>{{ s.version }} ({{ s.go }}, {{ s.os }}/{{ s.arch }})</dd>
            <dt>Console</dt>
            <dd>{{ consoleVersion }}</dd>
            <dt>Up since</dt>
            <dd>{{ rel(s.startedAt) }}</dd>
            <dt>State store</dt>
            <dd>
              {{ s.store.dialect }} · schema v{{ s.store.schemaVersion }} · prefix
              <code>{{ s.store.tablePrefix }}</code>
            </dd>
            <dt>Definitions</dt>
            <dd>
              revision {{ s.definitions.revision }} · {{ s.definitions.connections }} connections ·
              {{ s.definitions.pipelines }} pipelines
            </dd>
          </dl>
        </section>
        <section class="card card-body">
          <h2 class="mb-3">Security</h2>
          <dl class="kv">
            <dt>Local accounts</dt>
            <dd>
              {{ s.auth.localEnabled ? 'enabled (' + s.localUsers + ' accounts)' : 'disabled' }}
            </dd>
            <dt>OIDC</dt>
            <dd>{{ s.auth.oidcEnabled ? s.auth.oidcIssuer : 'disabled' }}</dd>
            <dt>Secret encryption</dt>
            <dd>
              @if (s.encryption.configured) {
                <app-status value="succeeded" [label]="'key ' + s.encryption.currentKeyId" />
              } @else {
                <app-status value="failed" label="no key — secrets cannot be stored" />
              }
            </dd>
          </dl>
        </section>
      </div>
    }
  `,
})
export class System {
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);
  readonly instances = signal<Instance[]>([]);
  readonly info = signal<any>(null);
  readonly consoleVersion = environment.version;
  readonly rel = (iso?: string) => relativeTime(iso);

  constructor() {
    poll(() => {
      this.api.get<Instance[]>('/instances').subscribe({
        next: (i) => this.instances.set(i),
        error: (e) => this.notifications.problem(e),
      });
      this.api.get<any>('/system/info').subscribe({ next: (s) => this.info.set(s) });
    });
  }

  errorCount(i: Instance): number {
    return Object.keys(i.info['errors'] ?? {}).length;
  }
}
