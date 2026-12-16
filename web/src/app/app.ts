import { Component, computed, effect, inject, signal } from '@angular/core';
import { RouterLink, RouterLinkActive, RouterOutlet } from '@angular/router';
import { environment } from '../environments/environment';
import { AuthService } from './core/auth/auth.service';
import { PasswordChange } from './features/auth/password-change';
import { SignIn } from './features/auth/sign-in';
import { Toasts } from './shared/notifications';

type Theme = 'system' | 'light' | 'dark';

@Component({
  selector: 'app-root',
  imports: [RouterOutlet, RouterLink, RouterLinkActive, SignIn, PasswordChange, Toasts],
  templateUrl: './app.html',
})
export class App {
  readonly auth = inject(AuthService);
  readonly theme = signal<Theme>((localStorage.getItem('eztl.theme') as Theme) || 'system');

  /** Navigation filtered by role: hiding what the server would refuse is a courtesy, not a control. */
  readonly navigation = computed(() => {
    const items = [
      { path: '/dashboard', label: 'Dashboard', icon: 'M3 12l9-9 9 9M5 10v10h14V10' },
      { path: '/pipelines', label: 'Pipelines', icon: 'M4 6h16M4 12h10M4 18h16' },
      {
        path: '/connections',
        label: 'Connections',
        icon: 'M10 13a5 5 0 007 0l3-3a5 5 0 00-7-7l-1 1M14 11a5 5 0 00-7 0l-3 3a5 5 0 007 7l1-1',
      },
      { path: '/secrets', label: 'Secrets', icon: 'M7 11V7a5 5 0 0110 0v4M5 11h14v10H5z' },
      { path: '/runs', label: 'Runs', icon: 'M5 3l14 9-14 9V3z' },
      { path: '/system', label: 'System', icon: 'M4 4h16v6H4zM4 14h16v6H4z' },
    ];
    if (this.auth.canManage()) {
      items.push({
        path: '/transfer',
        label: 'Import / export',
        icon: 'M12 3v12m0 0l-4-4m4 4l4-4M4 21h16',
      });
      items.push({
        path: '/audit',
        label: 'Audit log',
        icon: 'M9 5h11M9 12h11M9 19h11M4 5h.01M4 12h.01M4 19h.01',
      });
    }
    if (this.auth.isSuperAdmin()) {
      items.push({
        path: '/users',
        label: 'Users',
        icon: 'M16 11a4 4 0 10-8 0 4 4 0 008 0zM4 21a8 8 0 0116 0',
      });
    }
    return items;
  });

  readonly roleLabel = computed(
    () => [...this.auth.roles()].join(', ').replace(/_/g, ' ').toLowerCase() || 'no role',
  );
  readonly versions = computed(() => {
    const server = this.auth.methods().serverVersion;
    return `console ${environment.version}` + (server ? ` · api ${server}` : '');
  });

  constructor() {
    effect(() => {
      const theme = this.theme();
      const dark =
        theme === 'dark' ||
        (theme === 'system' && matchMedia('(prefers-color-scheme: dark)').matches);
      document.documentElement.classList.toggle('dark', dark);
      localStorage.setItem('eztl.theme', theme);
    });
  }

  cycleTheme(): void {
    const order: Theme[] = ['system', 'light', 'dark'];
    this.theme.set(order[(order.indexOf(this.theme()) + 1) % order.length]);
  }
}
