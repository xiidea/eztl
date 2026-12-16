import { LogLevel, PassedInitialConfig } from 'angular-auth-oidc-client';
import { environment } from '../../../environments/environment';

/**
 * Authorization code flow with PKCE. No client secret: a public client cannot keep one.
 *
 * Silent renew keeps a session alive past short access-token lifetimes. Tokens are held in
 * memory only (MemorySecurityStorage); a reload re-establishes the session from the provider's
 * own session, silently.
 */
export const authConfig: PassedInitialConfig = {
  config: {
    authority: environment.oidcAuthority,
    redirectUrl: window.location.origin,
    postLogoutRedirectUri: window.location.origin,
    clientId: environment.oidcClientId,
    scope: 'openid profile email',
    responseType: 'code',
    silentRenew: true,
    useRefreshToken: true,
    renewTimeBeforeTokenExpiresInSeconds: 30,
    // The console restores the user's location itself (AuthService.resumeReturnPath).
    triggerAuthorizationResultEvent: true,
    // Only the admin API receives the token. Attaching it to any other origin would leak it.
    secureRoutes: [environment.apiBase],
    logLevel: LogLevel.Warn,
  },
};
