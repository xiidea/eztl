import { HttpInterceptorFn } from '@angular/common/http';
import { inject } from '@angular/core';
import { environment } from '../../../environments/environment';
import { LocalSession } from './local-session';

/**
 * Attaches a locally issued token to admin API requests — and only to those. A bearer token
 * sent to any other host is a credential handed to a third party on every request.
 */
export const localTokenInterceptor: HttpInterceptorFn = (request, next) => {
  const token = inject(LocalSession).token();
  if (!token || !request.url.startsWith(environment.apiBase)) {
    return next(request);
  }
  return next(request.clone({ setHeaders: { Authorization: `Bearer ${token}` } }));
};
