import { Routes } from '@angular/router';
import { authGuard } from './core/auth/auth.guard';

/** Every feature is lazily loaded. */
export const routes: Routes = [
  { path: '', pathMatch: 'full', redirectTo: 'dashboard' },
  {
    path: 'dashboard',
    canActivate: [authGuard],
    loadComponent: () => import('./features/dashboard/dashboard').then((m) => m.Dashboard),
    title: 'Dashboard · Easy ETL',
  },
  {
    path: 'pipelines',
    canActivate: [authGuard],
    loadComponent: () => import('./features/pipelines/pipeline-list').then((m) => m.PipelineList),
    title: 'Pipelines · Easy ETL',
  },
  {
    path: 'pipelines/new',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/pipelines/pipeline-editor').then((m) => m.PipelineEditor),
    title: 'New pipeline · Easy ETL',
  },
  {
    path: 'pipelines/:id',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/pipelines/pipeline-detail').then((m) => m.PipelineDetail),
    title: 'Pipeline · Easy ETL',
  },
  {
    path: 'pipelines/:id/edit',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/pipelines/pipeline-editor').then((m) => m.PipelineEditor),
    title: 'Edit pipeline · Easy ETL',
  },
  {
    path: 'connections',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/connections/connection-list').then((m) => m.ConnectionList),
    title: 'Connections · Easy ETL',
  },
  {
    path: 'connections/new',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/connections/connection-form').then((m) => m.ConnectionForm),
    title: 'New connection · Easy ETL',
  },
  {
    path: 'connections/:name/edit',
    canActivate: [authGuard],
    loadComponent: () =>
      import('./features/connections/connection-form').then((m) => m.ConnectionForm),
    title: 'Edit connection · Easy ETL',
  },
  {
    path: 'secrets',
    canActivate: [authGuard],
    loadComponent: () => import('./features/secrets/secret-list').then((m) => m.SecretList),
    title: 'Secrets · Easy ETL',
  },
  {
    path: 'runs',
    canActivate: [authGuard],
    loadComponent: () => import('./features/runs/run-list').then((m) => m.RunList),
    title: 'Runs · Easy ETL',
  },
  {
    path: 'system',
    canActivate: [authGuard],
    loadComponent: () => import('./features/system/system').then((m) => m.System),
    title: 'System · Easy ETL',
  },
  {
    path: 'users',
    canActivate: [authGuard],
    loadComponent: () => import('./features/users/user-list').then((m) => m.UserList),
    title: 'Users · Easy ETL',
  },
  {
    path: 'audit',
    canActivate: [authGuard],
    loadComponent: () => import('./features/audit/audit-log').then((m) => m.AuditLog),
    title: 'Audit log · Easy ETL',
  },
  {
    path: 'transfer',
    canActivate: [authGuard],
    loadComponent: () => import('./features/transfer/import-export').then((m) => m.ImportExport),
    title: 'Import / export · Easy ETL',
  },
  { path: '**', redirectTo: 'dashboard' },
];
