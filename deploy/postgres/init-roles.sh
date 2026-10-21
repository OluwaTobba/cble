#!/bin/sh
# Bootstrap for the ledger database roles. Runs once, as the postgres superuser, when the data
# directory is empty (docker-entrypoint-initdb.d). Implements architecture section 15.2.
# Passwords come from the environment. Re-running on an initialized volume is a no-op because
# the entrypoint skips init scripts, so a failure here means a fresh volume is needed.
set -eu

: "${POSTGRES_DB:?POSTGRES_DB is required}"
: "${POSTGRES_USER:?POSTGRES_USER is required}"
: "${LEDGER_MIGRATOR_PASSWORD:?LEDGER_MIGRATOR_PASSWORD is required}"
: "${LEDGER_APP_PASSWORD:?LEDGER_APP_PASSWORD is required}"
: "${LEDGER_READONLY_PASSWORD:?LEDGER_READONLY_PASSWORD is required}"

psql -v ON_ERROR_STOP=1 \
     --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
     -v db="$POSTGRES_DB" \
     -v migrator_pw="$LEDGER_MIGRATOR_PASSWORD" \
     -v app_pw="$LEDGER_APP_PASSWORD" \
     -v readonly_pw="$LEDGER_READONLY_PASSWORD" <<'SQL'
-- Roles with no login and no privileged attributes. ledger_owner owns every ledger object.
CREATE ROLE ledger_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;

CREATE ROLE ledger_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD :'migrator_pw';
CREATE ROLE ledger_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD :'app_pw';
CREATE ROLE ledger_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD :'readonly_pw';

-- The schema is owned by ledger_owner, so objects created under that role are owned by it.
CREATE SCHEMA ledger AUTHORIZATION ledger_owner;

-- The migrator is a member without inherited rights: it must SET ROLE ledger_owner to run DDL.
GRANT ledger_owner TO ledger_migrator WITH INHERIT FALSE, SET TRUE;

-- Public schema and database defaults that would let any role create objects or use temp space.
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE TEMPORARY ON DATABASE :"db" FROM PUBLIC;

-- New functions in the ledger schema are not executable by PUBLIC. Grants are explicit.
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_owner IN SCHEMA ledger REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

GRANT CONNECT ON DATABASE :"db" TO ledger_migrator, ledger_app, ledger_readonly;
GRANT USAGE ON SCHEMA ledger TO ledger_migrator, ledger_app, ledger_readonly;
SQL

echo "ledger roles bootstrapped"
