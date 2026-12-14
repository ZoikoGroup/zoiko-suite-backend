-- BR-01b review report (read-only): live statements whose stored figures don't fit the account currency.
--
-- A bank statement records cash that actually moved, so every line amount and both balances must have no more
-- decimals than the account currency's ISO 4217 minor unit, and every line must be in the account currency.
-- ValidateStatement enforces this for new statements (QUARANTINED with the reason). Statements stored before BR-01b
-- are NOT re-quarantined automatically ("No Silent State Change"); this report lists them for a person to review
-- (docs/runbooks/br01b-statement-minor-units-review.md). It changes nothing.
--
-- The minor units come from currency-registry-svc (REF-02), never from this file: pass them as a JSON object,
--   psql -v minor_units='{"USD":2,"EUR":2,"JPY":0,"BHD":3}' -f br01b_statement_minor_units.sql
-- (the runbook shows how to export it). A statement whose currency is missing from that object is listed too,
-- never silently skipped. Run as the migration role: the report must see every tenant (RLS limits the app role).
--
-- Significant decimals are counted with min_scale(): stored text keeps at least four decimals (XC-04), so
-- 250.0000 is a valid USD amount and 250.0050 is not.

WITH units AS (
    SELECT key AS currency, value::int AS minor_unit
    FROM jsonb_each_text(:'minor_units'::jsonb)
),
live AS (
    SELECT s.tenant_id, s.statement_id, s.connection_id, c.currency, s.status,
           to_char(s.statement_date AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS statement_date,
           s.opening_balance, s.closing_balance, u.minor_unit
    FROM bank_statements s
    JOIN bank_connections c ON c.connection_id = s.connection_id
    LEFT JOIN units u ON u.currency = c.currency
    WHERE s.status NOT IN ('QUARANTINED', 'REJECTED')
),
problems AS (
    SELECT tenant_id, statement_id, connection_id, currency, status, statement_date,
           'currency missing from the supplied minor units' AS problem, NULL::int AS line_seq, NULL::text AS value
    FROM live WHERE minor_unit IS NULL
    UNION ALL
    SELECT tenant_id, statement_id, connection_id, currency, status, statement_date,
           'opening_balance has ' || min_scale(opening_balance) || ' decimals, ' || currency || ' allows ' || minor_unit,
           NULL, trim_scale(opening_balance)::text
    FROM live WHERE min_scale(opening_balance) > minor_unit
    UNION ALL
    SELECT tenant_id, statement_id, connection_id, currency, status, statement_date,
           'closing_balance has ' || min_scale(closing_balance) || ' decimals, ' || currency || ' allows ' || minor_unit,
           NULL, trim_scale(closing_balance)::text
    FROM live WHERE min_scale(closing_balance) > minor_unit
    UNION ALL
    SELECT l.tenant_id, l.statement_id, l.connection_id, l.currency, l.status, l.statement_date,
           'line amount has ' || min_scale(bl.amount) || ' decimals, ' || l.currency || ' allows ' || l.minor_unit,
           bl.line_seq, trim_scale(bl.amount)::text
    FROM live l
    JOIN bank_statement_lines bl ON bl.statement_id = l.statement_id AND bl.tenant_id = l.tenant_id
    WHERE min_scale(bl.amount) > l.minor_unit
    UNION ALL
    SELECT l.tenant_id, l.statement_id, l.connection_id, l.currency, l.status, l.statement_date,
           'line is in ' || bl.currency || ', the account currency is ' || l.currency,
           bl.line_seq, trim_scale(bl.amount)::text
    FROM live l
    JOIN bank_statement_lines bl ON bl.statement_id = l.statement_id AND bl.tenant_id = l.tenant_id
    WHERE bl.currency <> l.currency
)
SELECT tenant_id::text, statement_id::text, connection_id::text, currency, status, statement_date,
       problem, line_seq, value
FROM problems
ORDER BY tenant_id, statement_date, statement_id, line_seq NULLS FIRST, problem;
