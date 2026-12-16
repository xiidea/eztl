import { HttpClient } from '@angular/common/http';
import { Injectable, computed, inject, signal } from '@angular/core';
import { Router } from '@angular/router';
import { OidcSecurityService } from 'angular-auth-oidc-client';
import { firstValueFrom } from 'rxjs';
import { environment } from '../../../environments/environment';
import { LocalSession, claimsOf } from './local-session';

export type Role = 'SUPER_ADMIN' | 'ADMIN' | 'OPERATOR' | 'READ_ONLY';
export type Level = 'none' | 'read' | 'operate' | 'manage' | 'super';

const LEVELS: Level[] = ['none', 'read', 'operate', 'manage', 'super'];
const KNOWN: Role[] = ['SUPER_ADMIN', 'ADMIN', 'OPERATOR', 'READ_ONLY'];

/** Which sign-in methods the server has switched on. */
export interface AuthMethods {
  localEnabled: boolean;
  oidcEnabled: boolean;
  serverVersion?: string;
}

/**
 * Mirrors the server's rule: the highest role wins, and READ_ONLY caps everything at read.
 * Advisory only — the API re-checks every request.
 */
export function levelOf(roles: ReadonlySet<Role>): Level {
  let level = 0;
  if (roles.has('READ_ONLY')) level = Math.max(level, 1);
  if (roles.has('OPERATOR')) level = Math.max(level, 2);
  if (roles.has('ADMIN')) level = Math.max(level, 3);
  if (roles.has('SUPER_ADMIN')) level = Math.max(level, 4);
  if (roles.has('READ_ONLY')) level = Math.min(level, 1);
  return LEVELS[level];
}

/**
 * Who is signed in, and what the console should offer them.
 *
 * Two providers can be live at once and the console does not care which signed the caller in:
 * both issue tokens with the same claims. Everything here decides what to *show*; the server
 * decides what is allowed.
 */
@Injectable({ providedIn: 'root' })
export class AuthService {
  private readonly oidc = inject(OidcSecurityService);
  private readonly local = inject(LocalSession);
  private readonly http = inject(HttpClient);
  private readonly router = inject(Router);

  /** Set while an OIDC session is live so a reload knows to ask the provider again. Not a credential. */
  private static readonly OIDC_SIGNED_IN_KEY = 'eztl.oidc.signedIn';
  /** Set across the silent round trip so a failed one is not retried in a loop. */
  private static readonly SILENT_ATTEMPT_KEY = 'eztl.oidc.silentAttempt';
  /** Where to put the user back after the provider round trip. */
  private static readonly RETURN_PATH_KEY = 'eztl.oidc.returnTo';

  /** Where a turned-away visitor was headed (set by the guard); null means the dashboard. */
  intendedUrl: string | null = null;

  readonly authenticated = signal(false);
  readonly username = signal<string | null>(null);
  readonly subject = signal<string | null>(null);
  readonly roles = signal<ReadonlySet<Role>>(new Set());

  /** Defaults to neither until the server answers, so no form flashes for a disabled method. */
  readonly methods = signal<AuthMethods>({ localEnabled: false, oidcEnabled: false });
  readonly provider = signal<'local' | 'oidc' | null>(null);
  readonly mustChangePassword = this.local.mustChangePassword;

  /** The local account's id (null for federated sessions, whose subject names no local row). */
  readonly localUserId = computed(() => {
    const subject = this.subject();
    return subject?.startsWith('local:') ? subject.slice('local:'.length) : null;
  });

  readonly initials = computed(() => (this.username() ?? '??').slice(0, 2).toUpperCase());
  readonly level = computed(() => levelOf(this.roles()));
  readonly canOperate = computed(() => LEVELS.indexOf(this.level()) >= 2);
  readonly canManage = computed(() => LEVELS.indexOf(this.level()) >= 3);
  readonly isSuperAdmin = computed(() => this.level() === 'super');

  /** Completes once a session is established or ruled out; gates application start-up. */
  async initialise(): Promise<void> {
    this.methods.set(await this.loadMethods());

    // A stored local token wins: it can be checked without a network round trip.
    this.local.restore();
    const stored = this.local.token();
    if (stored) {
      this.adopt(stored, 'local');
      return;
    }
    if (!this.methods().oidcEnabled) {
      return;
    }
    const returningFromSilentAttempt = this.takeFlag(
      AuthService.SILENT_ATTEMPT_KEY,
      sessionStorage,
    );
    await this.establishOidcSession();
    if (this.authenticated()) {
      this.resumeReturnPath();
      return;
    }
    if (returningFromSilentAttempt) {
      // The provider has no session any more: this is the sign-in page's turn.
      this.removeItem(AuthService.OIDC_SIGNED_IN_KEY, localStorage);
      this.resumeReturnPath();
      return;
    }
    if (this.readItem(AuthService.OIDC_SIGNED_IN_KEY, localStorage)) {
      this.signInSilently();
      // Navigating away; never settle, so no sign-in screen flashes.
      return new Promise<void>(() => undefined);
    }
  }

  /** Redirects to the identity provider. */
  login(): void {
    this.rememberReturnPath(this.intendedUrl);
    this.oidc.authorize();
  }

  /** Signs in a local account. Throws the HTTP error so the form can tell 401 from 429 from offline. */
  async loginLocal(username: string, password: string): Promise<void> {
    await this.local.login(username, password);
    this.adopt(this.local.token()!, 'local');
    await this.enterConsole();
  }

  /** Adopts the token returned by a password change (the change revoked the previous one). */
  async adoptLocalToken(token: string): Promise<void> {
    this.local.adopt(token);
    this.adopt(token, 'local');
    await this.enterConsole();
  }

  logout(): void {
    const provider = this.provider();
    this.clearSession();
    this.removeItem(AuthService.OIDC_SIGNED_IN_KEY, localStorage);
    if (provider === 'oidc') {
      this.oidc.logoff().subscribe();
    } else {
      void this.router.navigateByUrl('/');
    }
  }

  /** Called when the API says this session is over (revoked/expired). */
  expire(): void {
    if (this.authenticated()) {
      this.intendedUrl = this.router.url;
      this.logout();
    }
  }

  private async enterConsole(): Promise<void> {
    // A must-change account is confined to the password screen until it has changed it.
    if (this.mustChangePassword()) {
      return;
    }
    const target = this.intendedUrl ?? '/dashboard';
    this.intendedUrl = null;
    await this.router.navigateByUrl(target);
  }

  private async loadMethods(): Promise<AuthMethods> {
    try {
      return await firstValueFrom(
        this.http.get<AuthMethods>(`${environment.apiBase}/auth/methods`),
      );
    } catch {
      return { localEnabled: false, oidcEnabled: false };
    }
  }

  private async establishOidcSession(): Promise<void> {
    const settled = firstValueFrom(this.oidc.checkAuth()).then(
      ({ isAuthenticated, accessToken }) => {
        if (isAuthenticated) {
          this.adopt(accessToken, 'oidc');
        }
      },
    );
    // Keep in step with silent renewals (roles may change).
    this.oidc.getAccessToken().subscribe((token) => {
      if (token) {
        this.adopt(token, 'oidc');
      }
    });
    return settled;
  }

  /**
   * Asks the provider for its existing session without showing it: a top-level redirect with
   * prompt=none (iframes fail when third-party cookies are blocked).
   */
  private signInSilently(): void {
    this.rememberReturnPath(
      window.location.pathname + window.location.search + window.location.hash,
    );
    this.writeItem(AuthService.SILENT_ATTEMPT_KEY, '1', sessionStorage);
    this.oidc.authorize(undefined, { customParams: { prompt: 'none' } });
  }

  private rememberReturnPath(path: string | null): void {
    if (path && path !== '/') {
      this.writeItem(AuthService.RETURN_PATH_KEY, path, sessionStorage);
    }
  }

  private resumeReturnPath(): void {
    const path = this.readItem(AuthService.RETURN_PATH_KEY, sessionStorage);
    this.removeItem(AuthService.RETURN_PATH_KEY, sessionStorage);
    const params = new URLSearchParams(window.location.search);
    if (path) {
      window.history.replaceState(null, '', path);
    } else if (params.has('error') || params.has('code')) {
      window.history.replaceState(null, '', '/');
    }
  }

  private takeFlag(key: string, storage: Storage): boolean {
    const set = this.readItem(key, storage) !== null;
    this.removeItem(key, storage);
    return set;
  }

  // Storage can be disabled or full; none of these markers is worth failing sign-in over.
  private readItem(key: string, storage: Storage): string | null {
    try {
      return storage.getItem(key);
    } catch {
      return null;
    }
  }

  private writeItem(key: string, value: string, storage: Storage): void {
    try {
      storage.setItem(key, value);
    } catch {
      // Ignored.
    }
  }

  private removeItem(key: string, storage: Storage): void {
    try {
      storage.removeItem(key);
    } catch {
      // Ignored.
    }
  }

  private clearSession(): void {
    this.local.clear();
    this.authenticated.set(false);
    this.provider.set(null);
    this.subject.set(null);
    this.username.set(null);
    this.roles.set(new Set());
  }

  /**
   * Projects a token's claims onto the signals the console renders from. Roles come from the
   * realm roles plus the console client's roles — the same two sources the server reads.
   */
  private adopt(accessToken: string, provider: 'local' | 'oidc'): void {
    const claims = claimsOf(accessToken);
    if (!claims) {
      return;
    }
    this.authenticated.set(true);
    this.provider.set(provider);
    if (provider === 'oidc') {
      this.writeItem(AuthService.OIDC_SIGNED_IN_KEY, '1', localStorage);
    }
    this.subject.set(claims.sub ?? null);
    this.username.set(claims.preferred_username ?? claims.email ?? claims.name ?? null);
    const granted = [
      ...(claims.realm_access?.roles ?? []),
      ...(claims.resource_access?.[environment.oidcClientId]?.roles ?? []),
    ];
    this.roles.set(new Set(granted.filter((r): r is Role => (KNOWN as string[]).includes(r))));
  }
}
