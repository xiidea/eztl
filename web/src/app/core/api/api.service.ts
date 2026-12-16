import { HttpClient, HttpErrorResponse, HttpHeaders, HttpParams } from '@angular/common/http';
import { Injectable, inject } from '@angular/core';
import { Observable, catchError, throwError } from 'rxjs';
import { environment } from '../../../environments/environment';
import { AuthService } from '../auth/auth.service';
import { Problem } from './models';

type Params = Record<string, string | number | boolean | undefined | null>;

/**
 * The single place HTTP concerns live. Every failure becomes an RFC 9457 problem, including
 * network failures that have no response at all, so callers never guess at an error's shape.
 */
@Injectable({ providedIn: 'root' })
export class ApiService {
  private readonly http = inject(HttpClient);
  private readonly auth = inject(AuthService);
  readonly base = environment.apiBase;

  get<T>(path: string, params?: Params): Observable<T> {
    return this.http
      .get<T>(`${this.base}${path}`, { params: toParams(params) })
      .pipe(catchError((e) => this.problem(e)));
  }

  getText(path: string): Observable<string> {
    return this.http
      .get(`${this.base}${path}`, { responseType: 'text' })
      .pipe(catchError((e) => this.problem(e)));
  }

  post<T>(
    path: string,
    body?: unknown,
    options: { ifMatch?: number; params?: Params } = {},
  ): Observable<T> {
    return this.http
      .post<T>(`${this.base}${path}`, body ?? {}, {
        headers: ifMatch(options.ifMatch),
        params: toParams(options.params),
      })
      .pipe(catchError((e) => this.problem(e)));
  }

  postText<T>(path: string, text: string, params?: Params): Observable<T> {
    return this.http
      .post<T>(`${this.base}${path}`, text, {
        headers: { 'Content-Type': 'application/yaml' },
        params: toParams(params),
      })
      .pipe(catchError((e) => this.problem(e)));
  }

  put<T>(path: string, body: unknown, version?: number): Observable<T> {
    return this.http
      .put<T>(`${this.base}${path}`, body, { headers: ifMatch(version) })
      .pipe(catchError((e) => this.problem(e)));
  }

  delete<T>(path: string, version?: number): Observable<T> {
    return this.http
      .delete<T>(`${this.base}${path}`, { headers: ifMatch(version) })
      .pipe(catchError((e) => this.problem(e)));
  }

  private problem(error: HttpErrorResponse) {
    if (error.status === 401) {
      // Revoked or expired: the console cannot do anything useful with this session any more.
      this.auth.expire();
    }
    let body = error.error;
    if (typeof body === 'string') {
      try {
        body = JSON.parse(body);
      } catch {
        // not JSON
      }
    }
    if (body && typeof body === 'object' && 'title' in body) {
      return throwError(() => body as Problem);
    }
    const problem: Problem = {
      type: 'about:blank',
      title: error.status === 0 ? 'Cannot reach the admin API' : 'Unexpected error',
      status: error.status,
      detail:
        error.status === 0
          ? 'The admin API did not respond. It may be restarting, or blocked by the browser.'
          : (error.message ?? 'The request failed.'),
    };
    return throwError(() => problem);
  }
}

/** Sends back the version last read, so a concurrent edit is refused instead of overwritten. */
function ifMatch(version?: number): HttpHeaders {
  return version === undefined
    ? new HttpHeaders()
    : new HttpHeaders({ 'If-Match': `"v${version}"` });
}

function toParams(values?: Params): HttpParams {
  let params = new HttpParams();
  for (const [key, value] of Object.entries(values ?? {})) {
    if (value !== undefined && value !== null && value !== '') {
      params = params.set(key, String(value));
    }
  }
  return params;
}
