#!/bin/sh
# Container smoke test: builds every image and runs the stack from an empty volume, as a fresh clone would.
# It covers what the Go tests do not: the Dockerfile, compose.yaml, the first-boot role script, migrations run from
# the image, the API's startup privilege guard, one request through the running container, and reconciliation.
#
# It runs in its own Compose project with its own ports and throwaway passwords, and removes that project's volume
# when it ends. It never touches the development project ("ledger") or its data. Needs docker, curl, and od.
set -eu

cd "$(dirname "$0")/.."

project=${SMOKE_PROJECT:-ledger-smoke}
if [ "$project" = ledger ]; then
    echo "smoke: refusing to use project 'ledger': this script deletes its project's volume" >&2
    exit 1
fi

random_hex() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }

# Shell variables take precedence over .env, so a developer's .env is not used.
POSTGRES_SUPERUSER_PASSWORD=$(random_hex)
LEDGER_MIGRATOR_PASSWORD=$(random_hex)
LEDGER_APP_PASSWORD=$(random_hex)
LEDGER_READONLY_PASSWORD=$(random_hex)
# Port 0 asks Docker for any free port, so the test cannot collide with another project.
POSTGRES_HOST_PORT=0
API_HOST_PORT=0
export POSTGRES_SUPERUSER_PASSWORD LEDGER_MIGRATOR_PASSWORD LEDGER_APP_PASSWORD LEDGER_READONLY_PASSWORD
export POSTGRES_HOST_PORT API_HOST_PORT


compose() { docker compose -p "$project" --profile tools "$@"; }

cleanup() {
    status=$?
    if [ "$status" -ne 0 ]; then
        echo "smoke: FAILED (exit $status). Container logs:" >&2
        compose logs --no-color --tail 40 >&2 || true
    fi
    compose down --volumes --remove-orphans >/dev/null 2>&1 || true
    exit "$status"
}
trap cleanup EXIT

fail() { echo "smoke: $*" >&2; exit 1; }

echo "smoke: building images"
compose build

echo "smoke: starting the stack from an empty volume"
compose down --volumes --remove-orphans >/dev/null 2>&1 || true
compose up -d api

address=$(compose port api 8080)
[ -n "$address" ] || fail "the api container published no port (did it exit?)"
base="http://${address}"

echo "smoke: waiting for the API"
i=0
until curl -fsS -o /dev/null "$base/readyz" 2>/dev/null; do
    i=$((i + 1))
    [ "$i" -lt 60 ] || fail "API not ready after 60 attempts"
    sleep 1
done

# field NAME JSON prints the string value of "NAME" in a flat JSON object.
field() { printf '%s' "$2" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }

echo "smoke: creating a customer and an account, then depositing"
customer=$(curl -fsS -X POST "$base/api/v1/customers" \
    -d '{"full_name":"Smoke Test","email":"smoke@example.test"}')
customer_id=$(field id "$customer")
[ -n "$customer_id" ] || fail "no customer id in: $customer"

account=$(curl -fsS -X POST "$base/api/v1/accounts" -H "X-Customer-ID: $customer_id" -d '{"currency":"NGN"}')
account_id=$(field account_id "$account")
[ -n "$account_id" ] || fail "no account id in: $account"

deposit() {
    curl -fsS -D - -o /dev/null -X POST "$base/api/v1/accounts/$account_id/deposits" \
        -H "X-Customer-ID: $customer_id" -H "Idempotency-Key: smoke-deposit-1" \
        -d '{"amount_minor":5000,"currency":"NGN"}' | tr -d '\r'
}
first=$(deposit)
printf '%s\n' "$first" | grep -q '^HTTP/1.1 201' || fail "deposit did not return 201: $first"
second=$(deposit)
printf '%s\n' "$second" | grep -qi '^Idempotent-Replayed: true' || fail "repeat deposit was not a replay: $second"

balance=$(curl -fsS "$base/api/v1/accounts/$account_id/balance" -H "X-Customer-ID: $customer_id")
printf '%s' "$balance" | grep -q '"balance_minor":5000[,}]' || fail "balance is not 5000 after two identical deposits: $balance"

echo "smoke: reconciling"
compose run --rm reconcile || fail "reconcile exited $?"

echo "smoke: passed"
