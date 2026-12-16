import {
  ApplicationConfig,
  inject,
  provideAppInitializer,
  provideBrowserGlobalErrorListeners,
  provideZonelessChangeDetection,
} from '@angular/core';
import { provideHttpClient, withInterceptors } from '@angular/common/http';
import { provideRouter, withComponentInputBinding } from '@angular/router';
import { AbstractSecurityStorage, authInterceptor, provideAuth } from 'angular-auth-oidc-client';
import { routes } from './app.routes';
import { authConfig } from './core/auth/auth.config';
import { AuthService } from './core/auth/auth.service';
import { localTokenInterceptor } from './core/auth/local-token.interceptor';
import { MemorySecurityStorage } from './core/auth/memory-security-storage';

export const appConfig: ApplicationConfig = {
  providers: [
    provideBrowserGlobalErrorListeners(),
    provideZonelessChangeDetection(),
    // Route parameters arrive as component inputs.
    provideRouter(routes, withComponentInputBinding()),
    // Both interceptors only ever attach a token to the admin API origin.
    provideHttpClient(withInterceptors([localTokenInterceptor, authInterceptor()])),
    provideAuth(authConfig),
    // After provideAuth so it replaces the library's sessionStorage default: OIDC tokens stay in memory.
    { provide: AbstractSecurityStorage, useClass: MemorySecurityStorage },
    // Resolve authentication before the first navigation, so the guard's first answer is the true one.
    provideAppInitializer(() => inject(AuthService).initialise()),
  ],
};
