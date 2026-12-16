import { inject } from '@angular/core';
import { CanActivateFn } from '@angular/router';
import { AuthService } from './auth.service';

/**
 * Keeps unauthenticated visitors out of the console shell, and remembers where they were going.
 *
 * Not a security control — the API refuses unauthenticated requests regardless. It only avoids
 * rendering a page that would immediately fill with 401s.
 */
export const authGuard: CanActivateFn = (_route, state) => {
  const auth = inject(AuthService);
  if (auth.authenticated()) {
    return true;
  }
  auth.intendedUrl = state.url;
  return false;
};
