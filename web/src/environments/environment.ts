/**
 * Runtime configuration.
 *
 * Read from a global the container's entrypoint writes (/config.js), so one
 * built image works in every environment; baking the API base or OIDC issuer
 * into the bundle would mean a rebuild to move it.
 */
declare global {
  interface Window {
    __eztl?: Partial<typeof defaults>;
  }
}

const defaults = {
  apiBase: 'http://localhost:8090/api/v1',
  oidcAuthority: 'http://localhost:8081/realms/eztl',
  oidcClientId: 'eztl-console',
  // Written by the image's entrypoint from the release it was built for; "dev" for `ng serve`.
  version: 'dev',
};

export const environment = { ...defaults, ...(window.__eztl ?? {}) };
