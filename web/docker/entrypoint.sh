#!/bin/sh
# Writes the console's runtime configuration (window.__eztl) and the content security policy.
# One image serves every environment: the API base and OIDC issuer are not baked into the bundle.
set -eu

API_BASE="${API_BASE:-/api/v1}"
OIDC_AUTHORITY="${OIDC_AUTHORITY:-}"
OIDC_CLIENT_ID="${OIDC_CLIENT_ID:-eztl-console}"

cat > /usr/share/nginx/html/config.js <<CONFIG
window.__eztl = {
  apiBase: "${API_BASE}",
  oidcAuthority: "${OIDC_AUTHORITY}",
  oidcClientId: "${OIDC_CLIENT_ID}",
  version: "${EZTL_VERSION:-dev}"
};
CONFIG

# connect-src: this origin, the API when it lives elsewhere, and the identity provider.
origin_of() { echo "$1" | sed -E 's#^(https?://[^/]+).*#\1#;t;d'; }
CONNECT="'self'"
api_origin="$(origin_of "$API_BASE")"; [ -n "$api_origin" ] && CONNECT="$CONNECT $api_origin"
idp_origin="$(origin_of "$OIDC_AUTHORITY")"; [ -n "$idp_origin" ] && CONNECT="$CONNECT $idp_origin"
export EZTL_CSP="default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src $CONNECT; form-action 'self' $idp_origin; frame-ancestors 'none'; base-uri 'self'"
# nginx's template step (20-envsubst-on-templates.sh) runs before this script, so render here.
envsubst '${EZTL_CSP}' < /etc/nginx/templates/default.conf.template > /etc/nginx/conf.d/default.conf
