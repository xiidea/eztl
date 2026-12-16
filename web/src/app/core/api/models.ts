/** Types mirroring the admin API (internal/admin/openapi.yaml). */

export interface FieldProblem {
  field: string;
  message: string;
}

export interface Problem {
  type: string;
  title: string;
  status: number;
  detail?: string;
  instance?: string;
  errors?: FieldProblem[];
}

export interface Token {
  accessToken: string;
  tokenType: string;
  expiresInSeconds: number;
  expiresAt: string;
}

export type ConnectionType = 'postgres' | 'sqlite' | 'http';
export type SecretPath = 'dsn' | 'auth.token' | 'auth.password' | 'auth.value';

export interface Connection {
  name: string;
  type: ConnectionType;
  description: string;
  config: Record<string, unknown>;
  secrets: Partial<Record<SecretPath, boolean>>;
  version: number;
  usedBy: string[];
  managed: 'database' | 'file';
  /** Source-only: destinations refuse it. Always true for http. */
  readOnly: boolean;
  createdAt: string;
  createdBy: string;
  updatedAt: string;
  updatedBy: string;
}

export interface TestResult {
  ok: boolean;
  latencyMs: number;
  detail: string;
}

export type RunStatus = 'running' | 'succeeded' | 'failed' | 'interrupted';

export interface Run {
  runKey: string;
  pipelineId: string;
  scheduledAt: string;
  status: RunStatus;
  owner: string;
  attempt: number;
  fencingToken: number;
  startedAt?: string;
  finishedAt?: string;
  durationMs?: number;
  recordsIn: number;
  recordsOut: number;
  error?: string;
}

export interface Lease {
  holder: string;
  fencingToken: number;
  expiresAt: string;
}

export interface Stats {
  byStatus: Record<string, number>;
  recordsIn: number;
  recordsOut: number;
}

export type Spec = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

export interface Pipeline {
  id: string;
  description: string;
  enabled: boolean;
  version: number;
  spec: Spec;
  schedule: string;
  nextRunAt?: string;
  lastRun?: Run;
  lease?: Lease;
  stats24h?: Stats;
  createdAt: string;
  createdBy: string;
  updatedAt: string;
  updatedBy: string;
}

export interface Validation {
  valid: boolean;
  problems: FieldProblem[];
}

export interface Preview {
  extracted: number;
  output: number;
  records: Record<string, unknown>[];
  truncated: boolean;
  durationMs: number;
}

export interface RunRequest {
  id: string;
  pipelineId: string;
  requestedBy: string;
  requestedAt: string;
  status: 'pending' | 'claimed' | 'done' | 'expired';
  claimedBy?: string;
  runKey?: string;
  message?: string;
}

export interface Checkpoint {
  pipelineId: string;
  runKey: string;
  cursor: string;
  fencingToken: number;
  updatedAt: string;
}

export interface Page<T> {
  items: T[];
  total: number;
  limit: number;
  offset: number;
}

export interface Instance {
  instanceId: string;
  version: string;
  startedAt: string;
  lastSeen: string;
  activeRuns: number;
  revision: number;
  stale: boolean;
  info: Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
}

export interface PipelineHealth {
  id: string;
  enabled: boolean;
  lastStatus?: RunStatus;
  lastRunAt?: string;
  nextRunAt?: string;
  running: boolean;
  runs24h: number;
  failed24h: number;
  recordsLoaded24h: number;
}

export interface Dashboard {
  pipelines: { total: number; enabled: number; running: number; failing: number };
  runs24h: Record<string, number>;
  recordsLoaded24h: number;
  instances: { live: number; stale: number };
  health: PipelineHealth[];
  recentFailures: Run[];
  pendingRunRequests: number;
}

export type Role = 'SUPER_ADMIN' | 'ADMIN' | 'OPERATOR' | 'READ_ONLY';

export interface LocalUser {
  id: string;
  username: string;
  displayName: string;
  email: string;
  roles: Role[];
  enabled: boolean;
  mustChangePassword: boolean;
  createdAt: string;
  createdBy: string;
  updatedAt: string;
}

export interface AuditEntry {
  id: string;
  at: string;
  actor: string;
  action: string;
  targetType: string;
  targetId: string;
  detail?: Record<string, unknown>;
}

export interface ImportResult {
  created: string[] | null;
  updated: string[] | null;
  skipped?: Record<string, string>;
  problems?: Record<string, string>;
  dryRun: boolean;
}

/** A named secret's metadata. The value is write-only and never returned. */
export interface NamedSecret {
  name: string;
  description: string;
  reference: string;
  usedBy: string[];
  version: number;
  createdAt: string;
  createdBy: string;
  updatedAt: string;
  updatedBy: string;
}
