import { HttpClient } from '@angular/common/http';
import { Injectable, inject, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { environment } from '../../../environments/environment';

/**
 * A session backed by a token the admin API issued (local account).
 *
 * Kept in `localStorage` so a refresh or a new tab does not sign the user out. That is a
 * deliberate trade: any script on this origin can read it, so an XSS bug becomes a stolen session.
 * The alternative — a cookie — needs CSRF protection on every mutating request, and the API is
 * cookie-free precisely so it has no CSRF surface. The console's strict content security policy is
 * what keeps the first risk small.
 */
@Injectable({ providedIn: 'root' })
export class LocalSession {
  private static readonly STORAGE_KEY = 'eztl.local.token';

  private readonly http = inject(HttpClient);

  readonly token = signal<string | null>(null);
  readonly mustChangePassword = signal(false);

  /** Restores a stored token, discarding an expired one before any page renders with it. */
  restore(): void {
    let stored: string | null = null;
    try {
      stored = localStorage.getItem(LocalSession.STORAGE_KEY);
    } catch {
      return;
    }
    if (!stored || isExpired(stored)) {
      this.clear();
      return;
    }
    this.adopt(stored);
  }

  async login(username: string, password: string): Promise<void> {
    const response = await firstValueFrom(
      this.http.post<{ accessToken: string }>(`${environment.apiBase}/auth/login`, {
        username,
        password,
      }),
    );
    this.adopt(response.accessToken);
  }

  /** Takes over a token the API returned (e.g. after a password change revoked the old one). */
  adopt(token: string): void {
    this.token.set(token);
    this.mustChangePassword.set(claimsOf(token)?.must_change_password === true);
    try {
      localStorage.setItem(LocalSession.STORAGE_KEY, token);
    } catch {
      // Works for this tab; it just won't survive a refresh.
    }
  }

  clear(): void {
    this.token.set(null);
    this.mustChangePassword.set(false);
    try {
      localStorage.removeItem(LocalSession.STORAGE_KEY);
    } catch {
      // Nothing to remove.
    }
  }
}

export interface TokenClaims {
  exp?: number;
  sub?: string;
  preferred_username?: string;
  name?: string;
  email?: string;
  groups?: string[];
  realm_access?: { roles?: string[] };
  resource_access?: Record<string, { roles?: string[] } | undefined>;
  must_change_password?: boolean;
}

/**
 * Reads a token's claims without verifying it. Display only: the server validates every request,
 * so a forged token changes what this console renders and nothing it can do.
 */
export function claimsOf(token: string): TokenClaims | null {
  try {
    const payload = token.split('.')[1].replace(/-/g, '+').replace(/_/g, '/');
    const bytes = Uint8Array.from(atob(payload), (c) => c.charCodeAt(0));
    return JSON.parse(new TextDecoder().decode(bytes)); // JWT payloads are UTF-8
  } catch {
    return null;
  }
}

function isExpired(token: string): boolean {
  const exp = claimsOf(token)?.exp;
  // A token with no expiry is not one this platform issued.
  return typeof exp !== 'number' || exp * 1000 <= Date.now();
}
