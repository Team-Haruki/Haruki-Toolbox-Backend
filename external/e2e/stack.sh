#!/bin/sh
# The disposable identity stack of the end to end test (internal/e2e): PostgreSQL, Redis,
# Kratos, Hydra, Oathkeeper, the identity ingress in front of them, a mailbox and the backend
# built from this tree.
#
#   external/e2e/stack.sh up        start it, replacing a running one: empty databases, new secrets
#   external/e2e/stack.sh logs      print the logs of its services
#   external/e2e/stack.sh idp off   make the identity state database refuse everybody; on: undo it
#   external/e2e/stack.sh hydra off stop Hydra; on: start it again
#   external/e2e/stack.sh admin ID  make the user with this ID an administrator
#   external/e2e/stack.sh down      remove it
#
# OAUTH2_ENFORCE_FRESH_LOGIN, OAUTH2_REMEMBER_LOGIN_SESSION, OAUTH2_LOGIN_TRANSACTIONS and
# OAUTH2_LINKED_LOGOUT (true or false) and IDENTITY_INGRESS_ORIGIN_CHECK (log or enforce) are taken
# from the environment of `up`; the test reads them back from the .env written here and expects the
# behaviour that belongs to them. Every other setting exported there is ignored.
# OAUTH2_LOGIN_TRANSACTIONS=true also turns on what it needs, the identity state database and the
# login hook of Kratos, and names two first-party clients, which the test registers.
set -eu
cd "$(dirname "$0")/../.."
env_file=external/e2e/.env
base=docker-compose.yml
override=external/e2e/docker-compose.e2e.yml

compose() {
  # Compose prefers exported variables to its env files. Without this, a shell that has the
  # settings of a real deployment loaded would connect the stack to that deployment.
  unset $(grep -ohE '\$\{[A-Z][A-Z0-9_]*' "$base" "$override" | tr -d '${')
  # Errors only: every ${...} of the access log format in .env.example is a warning otherwise.
  docker --log-level error compose -p haruki-identity-e2e --env-file .env.example --env-file "$env_file" \
    -f "$base" -f "$override" "$@"
}

secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }

up() {
  # On top of .env.example. The .test domains lead nowhere: the test sends requests for them to
  # the ports below.
  gamedata_password=$(secret)
  recovery_token=$(secret)
  idp_db_url='' login_hook_token='' first_party_clients=''
  if [ "${OAUTH2_LOGIN_TRANSACTIONS:-false}" = true ]; then
    idp_db_url="postgres://idp:$gamedata_password@postgres:5432/idp?sslmode=disable"
    login_hook_token=$(secret)
    first_party_clients=e2e-first-party,e2e-first-party-public
  fi
  cat >"$env_file" <<ENV
STACK_HOST_ROOT=./external
BACKEND_IMAGE=haruki-toolbox-backend:e2e
HARUKI_RUNTIME_CONFIG_CUTOVER=1
OATHKEEPER_PROXY_PORT=14455
KRATOS_PUBLIC_PORT=14433
BACKEND_PORT=14466
BACKEND_INTERNAL_PORT=16667
E2E_RELAY_PORT=14480
E2E_HYDRA_ADMIN_PORT=14446
MAILPIT_WEB_PORT=14425
E2E_COOKIE_DOMAIN=haruki.e2e.test
FRONTEND_PUBLIC_URL=https://haruki.e2e.test
BACKEND_PUBLIC_BASE_URL=https://api.haruki.e2e.test
HYDRA_PUBLIC_BASE_URL=https://api.haruki.e2e.test
KRATOS_PUBLIC_BASE_URL=https://auth.haruki.e2e.test
ASSET_PUBLIC_BASE_URL=https://assets.haruki.e2e.test
KRATOS_PASSKEY_RP_ID=haruki.e2e.test
KRATOS_PASSKEY_RP_ORIGIN=https://haruki.e2e.test
OAUTH2_ENFORCE_FRESH_LOGIN=${OAUTH2_ENFORCE_FRESH_LOGIN:-false}
OAUTH2_REMEMBER_LOGIN_SESSION=${OAUTH2_REMEMBER_LOGIN_SESSION:-false}
OAUTH2_LOGIN_TRANSACTIONS=${OAUTH2_LOGIN_TRANSACTIONS:-false}
OAUTH2_FIRST_PARTY_CLIENTS=$first_party_clients
OAUTH2_LINKED_LOGOUT=${OAUTH2_LINKED_LOGOUT:-false}
IDP_DB_URL=$idp_db_url
IDP_LOGIN_HOOK_TOKEN=$login_hook_token
IDENTITY_INGRESS_ORIGIN_CHECK=${IDENTITY_INGRESS_ORIGIN_CHECK:-log}
SMTP_CONNECTION_URI=smtp://mailpit:1025/?disable_starttls=true
SMTP_FROM_ADDRESS=no-reply@haruki.e2e.test
AFDIAN_SYNC_ENABLED=false
WEBHOOK_ENABLED=false
SEKAI_API_ENDPOINT=
HARUKI_BOT_DB_URL=
POSTGRES_PASSWORD=$(secret)
REDIS_PASSWORD=$(secret)
KRATOS_DB_USER=kratos
KRATOS_DB_PASSWORD=$(secret)
HYDRA_DB_USER=hydra
HYDRA_DB_PASSWORD=$(secret)
HARUKI_DB_USER=haruki
HARUKI_DB_PASSWORD=$gamedata_password
GAME_DATA_URL=postgres://haruki:$gamedata_password@postgres:5432/gamedata?sslmode=disable
KRATOS_COOKIE_SECRET=$(secret)
KRATOS_CIPHER_SECRET=$(secret)
KRATOS_RECOVERY_HOOK_TOKEN=$recovery_token
KRATOS_RECOVERY_HOOK_TOKEN_SHA256=$(printf %s "$recovery_token" | shasum -a 256 | cut -d' ' -f1)
HYDRA_SYSTEM_SECRET=$(secret)
HYDRA_SUBJECT_SALT=$(secret)
OATHKEEPER_SHARED_SECRET=$(secret)
TRACKER_AUTH_PROXY_SECRET=$(secret)
ENV
  compose down -v
  # The ingress and the services behind it do not depend on each other, so both are named.
  compose up -d --build --wait identity-ingress oathkeeper
}

idp() {
  case "$1" in
  on) allow=true ;;
  off) allow=false ;;
  *) echo "usage: $0 idp on|off" >&2 && exit 2 ;;
  esac
  compose exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -q -o /dev/null \
    -c "ALTER DATABASE idp ALLOW_CONNECTIONS $allow" \
    -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'idp'"
}

hydra() {
  case "$1" in
  on) compose start hydra ;;
  off) compose stop hydra ;;
  *) echo "usage: $0 hydra on|off" >&2 && exit 2 ;;
  esac
}

admin() {
  compose exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d toolbox -q \
    -c "UPDATE users SET role = 'admin' WHERE id = '$1'"
}

down() {
  compose down -v
  rm "$env_file"
}

case "${1:-}" in
up) up ;;
down) down ;;
logs) compose logs --no-color ;;
idp) idp "${2:-}" ;;
hydra) hydra "${2:-}" ;;
admin) admin "${2:-}" ;;
*)
  echo "usage: $0 up|logs|idp on|idp off|hydra on|hydra off|admin ID|down" >&2
  exit 2
  ;;
esac
