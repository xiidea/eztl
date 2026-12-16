import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ApiService } from '../../core/api/api.service';
import { RunRequest } from '../../core/api/models';
import { Notifications } from '../../shared/notifications';

/**
 * Queues a "run now" request and follows it until a worker has served it, reporting the outcome.
 * The run itself goes through the same lease and claim protocol as scheduled runs.
 */
@Injectable({ providedIn: 'root' })
export class RunNow {
  private readonly api = inject(ApiService);
  private readonly notifications = inject(Notifications);

  async trigger(pipelineId: string, onDone?: () => void): Promise<void> {
    let req: RunRequest;
    try {
      req = await firstValueFrom(this.api.post<RunRequest>(`/pipelines/${pipelineId}/runs`));
    } catch (p) {
      this.notifications.problem(p);
      return;
    }
    this.notifications.info(
      `Run requested for ${pipelineId}`,
      'A worker will pick it up on its next tick.',
    );
    for (let i = 0; i < 120; i++) {
      await new Promise((r) => setTimeout(r, 2000));
      try {
        req = await firstValueFrom(this.api.get<RunRequest>(`/run-requests/${req.id}`));
      } catch {
        continue;
      }
      if (req.status === 'done' || req.status === 'expired') {
        const outcome = req.message ?? req.status;
        if (outcome.startsWith('succeeded') || outcome.startsWith('skipped_done')) {
          this.notifications.success(
            `${pipelineId}: ${outcome.split(':')[0].replace('_', ' ')}`,
            req.runKey,
          );
        } else {
          this.notifications.problem({
            type: '',
            status: 0,
            title: `${pipelineId}: ${outcome.split(':')[0]}`,
            detail: outcome,
          });
        }
        onDone?.();
        return;
      }
    }
  }
}
