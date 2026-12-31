#!/usr/bin/env bash
# init-db-phase7.sh
# Creates all Phase 7 databases and runs migrations
set -euo pipefail

PGUSER="${POSTGRES_USER:-postgres}"

create_db_and_migrate() {
  DB="$1"
  MIGRATION_FILE="$2"
  echo "Creating database: $DB..."
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname postgres <<-EOSQL
    CREATE DATABASE $DB;
EOSQL
  echo "Applying migration to $DB from $MIGRATION_FILE..."
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname "$DB" -f "$MIGRATION_FILE"
  echo "Database $DB ready."
}

create_db_and_migrate "zoiko_connectivity_api_bridge" "/migrations/connectivity-api-bridge/001_init.sql"
# 001 alone leaves no row-level security (002) and none of the connector
# governance schema or the transactional outbox (003), nor the XIC contract registry (004) , connection layer (005) and inbound gateway (006) outbound engine (007) and provider callbacks (008); apply every migration the
# service ships, in order.
for f in /migrations/connectivity-api-bridge/002_add_rls.sql /migrations/connectivity-api-bridge/003_connector_management.sql /migrations/connectivity-api-bridge/004_xic_registry.sql /migrations/connectivity-api-bridge/005_xic_connections.sql /migrations/connectivity-api-bridge/006_xic_inbound.sql /migrations/connectivity-api-bridge/007_xic_outbound.sql /migrations/connectivity-api-bridge/008_xic_callbacks.sql /migrations/connectivity-api-bridge/009_xic_batch.sql /migrations/connectivity-api-bridge/010_xic_reconciliation.sql /migrations/connectivity-api-bridge/011_xic_rollout.sql; do
  echo "Applying $f to zoiko_connectivity_api_bridge..."
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname zoiko_connectivity_api_bridge -f "$f"
done
create_db_and_migrate "zoiko_banking_connector" "/migrations/banking-connector/001_init.sql"
# 001 alone left banking-connector-svc with no row-level security (002), none
# of BNK-02/03/04 (003-006, 008-009), no eventing outbox (007) -- so the
# service refused to start ("eventing outbox schema missing") -- and no
# account-number token table (010). Apply every migration it ships, in name
# order, skipping the .down. files (its 001/002 predate the .up.sql naming).
for f in $(LC_ALL=C ls /migrations/banking-connector/*.sql | grep -v '\.down\.' | LC_ALL=C sort); do
  [ "$(basename "$f")" = "001_init.sql" ] && continue
  echo "Applying $f to zoiko_banking_connector..."
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname zoiko_banking_connector -f "$f"
done
create_db_and_migrate "zoiko_hris_connector" "/migrations/hris-connector/001_init.sql"
create_db_and_migrate "zoiko_tax_authority_interface" "/migrations/tax-authority-interface/001_init.sql"
create_db_and_migrate "zoiko_esignature_integration" "/migrations/esignature-integration/001_init.sql"
# 001 alone leaves esignature-integration-svc without RLS (002), DRC-05
# orchestration (003), idempotency keys (004), contract link (005), LEG-08
# governance (006) and row_version (007); apply every migration it ships, in
# name order, skipping the .down. files.
for f in $(LC_ALL=C ls /migrations/esignature-integration/*.sql | grep -v '\.down\.' | LC_ALL=C sort); do
  [ "$(basename "$f")" = "001_init.sql" ] && continue
  echo "Applying $f to zoiko_esignature_integration..."
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname zoiko_esignature_integration -f "$f"
done
create_db_and_migrate "zoiko_external_data_feed" "/migrations/external-data-feed/001_init.sql"

echo "Phase 7 databases provisioned & migrated successfully."

# ── Runtime role: zoiko_app (least-privilege, RLS-respecting) ──────────────
# See init-db.sh (main stack) for the full rationale — every service must
# stop connecting as the Postgres superuser, which bypasses Row-Level
# Security unconditionally regardless of how correct the policies are.
psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname "postgres" <<-EOSQL
    CREATE ROLE zoiko_app WITH LOGIN PASSWORD 'zoiko_app_password' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
EOSQL

for db in zoiko_connectivity_api_bridge zoiko_banking_connector zoiko_hris_connector \
    zoiko_tax_authority_interface zoiko_esignature_integration zoiko_external_data_feed; do
    psql -v ON_ERROR_STOP=1 --username "$PGUSER" --dbname "$db" <<-EOSQL
        GRANT CONNECT ON DATABASE $db TO zoiko_app;
        GRANT USAGE ON SCHEMA public TO zoiko_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO zoiko_app;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO zoiko_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO zoiko_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO zoiko_app;
EOSQL
done
echo "zoiko_app role provisioned across Phase 7 databases."
