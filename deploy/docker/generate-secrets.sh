#!/usr/bin/env bash
# Creates the secret files docker-compose mounts at /run/secrets, once.
# Never overwrites: regenerating crypto_key would make every stored connection
# secret undecryptable.
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p secrets
gen() {
  if [[ -e "secrets/$1" ]]; then echo "  exists, left alone: $1"; return; fi
  printf '%s' "$2" > "secrets/$1"; chmod 600 "secrets/$1"; echo "  created: $1"
}
gen db_password        "$(openssl rand -base64 24 | tr -d '\n/+=' | cut -c1-24)"
gen crypto_key         "$(openssl rand -base64 32)"
gen jwt_secret         "$(openssl rand -base64 48 | tr -d '\n')"
gen bootstrap_password "$(openssl rand -base64 18 | tr -d '\n/+=' | cut -c1-18)"
chmod 700 secrets
echo
echo "Bootstrap admin: username 'admin', password in secrets/bootstrap_password"
echo "(you must change it at first sign-in). Back up secrets/crypto_key separately"
echo "from database backups: it decrypts every stored connection secret."
