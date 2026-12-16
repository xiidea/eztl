import { HttpClient, provideHttpClient, withInterceptors } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { TestBed } from '@angular/core/testing';
import { describe, expect, it, beforeEach, afterEach } from 'vitest';
import { environment } from '../../../environments/environment';
import { Role, levelOf } from './auth.service';
import { LocalSession, claimsOf } from './local-session';
import { localTokenInterceptor } from './local-token.interceptor';

function token(claims: object): string {
  const b64 = (o: object) =>
    btoa(String.fromCharCode(...new TextEncoder().encode(JSON.stringify(o))))
      .replace(/=+$/, '')
      .replace(/\+/g, '-')
      .replace(/\//g, '_');
  return `${b64({ alg: 'HS256' })}.${b64(claims)}.sig`;
}

describe('role levels mirror the server', () => {
  const lvl = (...r: Role[]) => levelOf(new Set(r));
  it('takes the highest role', () => {
    expect(lvl()).toBe('none');
    expect(lvl('READ_ONLY')).toBe('read');
    expect(lvl('OPERATOR')).toBe('operate');
    expect(lvl('ADMIN', 'OPERATOR')).toBe('manage');
    expect(lvl('SUPER_ADMIN')).toBe('super');
  });
  it('treats READ_ONLY as a ceiling', () => {
    expect(lvl('SUPER_ADMIN', 'READ_ONLY')).toBe('read');
  });
});

describe('token claims', () => {
  it('decodes base64url payloads, including non-ASCII names', () => {
    const c = claimsOf(
      token({ preferred_username: 'zoë', realm_access: { roles: ['ADMIN'] }, exp: 1 }),
    );
    expect(c?.preferred_username).toBe('zoë');
    expect(c?.realm_access?.roles).toEqual(['ADMIN']);
  });
  it('returns null for garbage', () => {
    expect(claimsOf('not-a-token')).toBeNull();
  });
});

describe('local token interceptor', () => {
  let http: HttpClient;
  let ctl: HttpTestingController;
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        provideHttpClient(withInterceptors([localTokenInterceptor])),
        provideHttpClientTesting(),
      ],
    });
    http = TestBed.inject(HttpClient);
    ctl = TestBed.inject(HttpTestingController);
    TestBed.inject(LocalSession).token.set('secret-token');
  });
  afterEach(() => ctl.verify());

  it('sends the token to the admin API', () => {
    http.get(`${environment.apiBase}/pipelines`).subscribe();
    expect(
      ctl.expectOne(`${environment.apiBase}/pipelines`).request.headers.get('Authorization'),
    ).toBe('Bearer secret-token');
  });

  it('never sends it to any other origin', () => {
    http.get('https://cdn.example.com/x.js').subscribe();
    expect(ctl.expectOne('https://cdn.example.com/x.js').request.headers.has('Authorization')).toBe(
      false,
    );
  });
});

describe('local session', () => {
  it('discards an expired stored token', () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient()] });
    localStorage.setItem('eztl.local.token', token({ exp: 1 }));
    const s = TestBed.inject(LocalSession);
    s.restore();
    expect(s.token()).toBeNull();
    expect(localStorage.getItem('eztl.local.token')).toBeNull();
  });
  it('adopts a valid token and its must-change flag', () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient()] });
    const s = TestBed.inject(LocalSession);
    s.adopt(token({ exp: Date.now() / 1000 + 3600, must_change_password: true }));
    expect(s.mustChangePassword()).toBe(true);
  });
});
