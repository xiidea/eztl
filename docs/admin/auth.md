# Authentication and roles

The admin API accepts two kinds of token, alone or together. The design follows Easy NGINX
Admin's:

- **Local accounts**: usernames and bcrypt-hashed passwords held by Easy ETL, signed in through
  `POST /auth/login`, which issues a short HS256 token.
- **OIDC**: tokens from an identity provider such as Keycloak, Entra ID or Okta, obtained by the
  console through the authorization code flow with PKCE.

Both carry the same Keycloak-shaped claims (`sub`, `preferred_username`, `realm_access.roles`), so
everything after sign-in is identical. The verifier is chosen by the token's `iss`: a local token
is never checked against the IdP's keys, or the reverse.

## Roles

| Role | Can |
|---|---|
| `READ_ONLY` | View everything except users and the audit log. **Also a ceiling:** an account holding it can never change anything, whatever other roles it has. |
| `OPERATOR` | READ_ONLY, plus enable/disable pipelines and "run now". |
| `ADMIN` | OPERATOR, plus create/edit/delete connections and pipelines, test connections, preview, reset checkpoints, import/export, audit log. |
| `SUPER_ADMIN` | ADMIN, plus local user administration. |

An authenticated account with none of these roles gets `403` everywhere. The console hides actions
the caller can't perform, but the API checks every request on its own.

## Local accounts

Enable them with `auth.local_enabled: true` and a signing secret of at least 32 bytes, identical on
every admin replica:

```yaml
auth:
  local_enabled: true
  jwt_secret: "${ETL_AUTH_JWT_SECRET}"     # or ETL_AUTH_JWT_SECRET_FILE
  token_ttl: 8h
```

- **Bootstrap.** With `ETL_AUTH_BOOTSTRAP_USERNAME` / `ETL_AUTH_BOOTSTRAP_PASSWORD` (or
  `..._PASSWORD_FILE`) set and **no** local account existing, the admin API creates one
  SUPER_ADMIN. It never re-creates one you deleted. The account must change its password at first
  sign-in, because the configured password has been readable by anything that reads
  configuration. Remove those variables afterwards.
- **Forced password change.** Accounts created or reset by an administrator must choose their own
  password before doing anything else. The API enforces this, not just the console.
- **Revocation.** Disabling, deleting, changing roles or changing the password ends every token
  already issued for that account at once, through a per-account token version.
- **Last administrator.** The last enabled SUPER_ADMIN cannot be deleted, disabled or demoted.
- **Password policy.** At least 12 characters, not containing the username.
- **Brute force.** Logins are rate limited per username and client (5 quick attempts, then one
  every 20 seconds), and every failure returns the same message.

## OIDC (e.g. Keycloak)

```yaml
auth:
  oidc_enabled: true
  oidc_issuer: https://sso.example.com/realms/eztl   # exactly the tokens' iss
  oidc_client_id: eztl-console                       # required audience + client-role source
  # oidc_jwks_url: http://keycloak.internal/realms/eztl/protocol/openid-connect/certs
```

Provider requirements:

1. A **public** client (`eztl-console`) with the standard flow and PKCE S256. Redirect URIs and
   web origins point at the console.
2. An **audience mapper** that puts `eztl-console` into access tokens' `aud`. Tokens without it are
   refused, so a token minted for another application in the same realm can't be replayed here.
3. Roles named `SUPER_ADMIN`, `ADMIN`, `OPERATOR` or `READ_ONLY`, either as realm roles or as
   client roles of `eztl-console`. Other clients' roles are ignored.

The admin API performs discovery against `oidc_issuer` at start-up (retrying until
`startup_timeout`), so a wrong issuer stops the server instead of failing the first request. When
the API reaches the IdP by a different hostname than the browser does (Docker networks,
split-horizon DNS), set `oidc_jwks_url`. Keys are then fetched from there, while `iss` is still
checked against `oidc_issuer`.

The console reads `OIDC_AUTHORITY` and `OIDC_CLIENT_ID` from its runtime config (`/config.js`).
OIDC tokens are kept in memory only. A reload re-establishes the session silently with
`prompt=none`.

`deploy/docker/keycloak/realm-eztl.json` is a ready-made development realm with the client,
mapper, roles and four demo users (`alice`, `adam`, `oscar`, `rita`, one per role; password
`<username>-dev-password`). Start it with the compose `oidc` profile.

## Environment variables

| Variable | Purpose |
|---|---|
| `ETL_AUTH_LOCAL_ENABLED`, `ETL_AUTH_OIDC_ENABLED` | Toggle methods |
| `ETL_AUTH_JWT_SECRET` / `_FILE` | Local token signing secret (≥ 32 bytes) |
| `ETL_AUTH_TOKEN_TTL` | Local token lifetime (1m–168h, default 8h) |
| `ETL_AUTH_BOOTSTRAP_USERNAME`, `ETL_AUTH_BOOTSTRAP_PASSWORD` / `_FILE` | First administrator |
| `ETL_AUTH_OIDC_ISSUER`, `ETL_AUTH_OIDC_CLIENT_ID`, `ETL_AUTH_OIDC_JWKS_URL` | OIDC settings |
| `ETL_ADMIN_HTTP_ADDR`, `ETL_ADMIN_CORS_ORIGINS` | Listen address; comma-separated console origins (only when the console is on another origin) |
