#!/bin/bash
# init-db-phase5.sh — Creates Phase 5 databases and applies their migrations.
set -e

run_sql() {
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$1" -c "$2"
}

create_db() {
  echo "Creating database: $1..."
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "postgres" <<-EOSQL
    CREATE DATABASE $1;
EOSQL
}

# Applies the named first migration, then every later forward migration the
# service ships in the same directory (name order, *.down.sql skipped). The
# callers below only name 000001, which used to leave every later migration
# (outbox, RLS, legal-domain tables, ...) unapplied on a fresh phase-5 volume.
apply_migration() {
  echo "Applying migration: $1 -> $2"
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$1" -f "$2"
  local dir f
  dir="$(dirname "$2")"
  for f in $(LC_ALL=C ls "$dir"/*.sql | grep -v '\.down\.sql$' | LC_ALL=C sort); do
    [ "$f" = "$2" ] && continue
    echo "Applying migration: $1 -> $f"
    psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$1" -f "$f"
  done
}

# ── Contract Lifecycle ────────────────────────────────────────────────────────
create_db contract_lifecycle
apply_migration contract_lifecycle /migrations/contract-lifecycle/000001_initial_schema.up.sql

# ── Clause Template ───────────────────────────────────────────────────────────
create_db clause_template
apply_migration clause_template /migrations/clause-template/000001_initial_schema.up.sql

# ── Obligation Tracking ───────────────────────────────────────────────────────
create_db obligation_tracking
apply_migration obligation_tracking /migrations/obligation-tracking/000001_initial_schema.up.sql

# ── Board Resolutions ─────────────────────────────────────────────────────────
create_db board_resolutions
apply_migration board_resolutions /migrations/board-resolutions/000001_initial_schema.up.sql

# ── Corporate Actions ─────────────────────────────────────────────────────────
create_db corporate_actions
apply_migration corporate_actions /migrations/corporate-actions/000001_initial_schema.up.sql

# ── Counterparty Management ───────────────────────────────────────────────────
create_db counterparty_management
apply_migration counterparty_management /migrations/counterparty-management/000001_initial_schema.up.sql

# ── Tax Rules ─────────────────────────────────────────────────────────────────
create_db tax_rules
apply_migration tax_rules /migrations/tax-rules/000001_initial_schema.up.sql

# ── Tax Determination ─────────────────────────────────────────────────────────
create_db tax_determination
apply_migration tax_determination /migrations/tax-determination/000001_initial_schema.up.sql

# ── VAT/GST ───────────────────────────────────────────────────────────────────
create_db vat_gst
apply_migration vat_gst /migrations/vat-gst/000001_initial_schema.up.sql

# ── Corporate Tax ─────────────────────────────────────────────────────────────
create_db corporate_tax
apply_migration corporate_tax /migrations/corporate-tax/000001_initial_schema.up.sql

# ── Withholding Tax ───────────────────────────────────────────────────────────
create_db withholding_tax
apply_migration withholding_tax /migrations/withholding-tax/000001_initial_schema.up.sql

# ── Filing Preparation ────────────────────────────────────────────────────────
create_db filing_preparation
apply_migration filing_preparation /migrations/filing-preparation/000001_initial_schema.up.sql

# ── Filing Tracker ────────────────────────────────────────────────────────────
create_db filing_tracker
apply_migration filing_tracker /migrations/filing-tracker/000001_initial_schema.up.sql

# ── Compliance Status ─────────────────────────────────────────────────────────
create_db compliance_status
apply_migration compliance_status /migrations/compliance-status/000001_initial_schema.up.sql

# ── Exception & Escalation ───────────────────────────────────────────────────
create_db exception_escalation
apply_migration exception_escalation /migrations/exception-escalation/000001_initial_schema.up.sql

echo "=== Phase 5 databases initialised successfully ==="

# ── Runtime role: zoiko_app (least-privilege, RLS-respecting) ──────────────
# See init-db.sh (main stack) for the full rationale — every service must
# stop connecting as the Postgres superuser, which bypasses Row-Level
# Security unconditionally regardless of how correct the policies are.
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "postgres" <<-EOSQL
    CREATE ROLE zoiko_app WITH LOGIN PASSWORD 'zoiko_app_password' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
EOSQL

for db in contract_lifecycle clause_template obligation_tracking board_resolutions \
    corporate_actions counterparty_management tax_rules tax_determination vat_gst \
    corporate_tax withholding_tax filing_preparation filing_tracker compliance_status \
    exception_escalation; do
    psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$db" <<-EOSQL
        GRANT CONNECT ON DATABASE $db TO zoiko_app;
        GRANT USAGE ON SCHEMA public TO zoiko_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO zoiko_app;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO zoiko_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO zoiko_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO zoiko_app;
EOSQL
done
echo "zoiko_app role provisioned across Phase 5 databases."
