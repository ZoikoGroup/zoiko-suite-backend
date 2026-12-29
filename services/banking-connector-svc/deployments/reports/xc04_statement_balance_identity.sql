-- XC-04 review report (READ-ONLY): statements that are not QUARANTINED/REJECTED yet whose STORED figures fail the
-- BNK-03 identity "opening + activity = closing" exactly. Run after migration 013, as the migration role (it must
-- see every tenant). It never changes anything: per the XC-04 decision, accepted bank evidence is not re-quarantined
-- automatically ("No Silent State Change"); a person compares each row with the raw statement file
-- (raw_file_document_id / raw_file_checksum_sha256) and acts through the existing quarantine/reprocess commands.
-- See docs/runbooks/xc04-statement-balance-review.md.
--
-- Why rows can appear:
--   * the old 0.005 float tolerance accepted a real sub-cent difference (e.g. 4 fils on a BHD statement);
--   * ingestion altered a figure before migration 013 (float8 -> numeric kept 15 significant digits; NUMERIC(18,4)
--     rounded a 5th decimal), so the stored figures no longer add up;
--   * the legacy header-only route (XC-05) accepted a statement with no lines and opening <> closing.
-- A statement whose figures were altered but still happen to add up cannot be found from the database alone; only
-- the raw file can show it (see the runbook).

SELECT s.tenant_id,
       s.statement_id,
       s.connection_id,
       s.statement_date,
       s.status,
       s.opening_balance::text                                     AS opening_balance,
       COALESCE(l.total, 0)::text                                  AS sum_of_lines,
       s.closing_balance::text                                     AS closing_balance,
       (s.opening_balance + COALESCE(l.total, 0) - s.closing_balance)::text AS difference,
       COALESCE(l.line_count, 0)                                   AS line_count,
       s.raw_file_document_id,
       s.raw_file_checksum_sha256
FROM bank_statements s
LEFT JOIN LATERAL (
    SELECT SUM(amount) AS total, COUNT(*) AS line_count
    FROM bank_statement_lines
    WHERE statement_id = s.statement_id AND tenant_id = s.tenant_id
) l ON true
WHERE s.status NOT IN ('QUARANTINED', 'REJECTED')
  AND s.opening_balance + COALESCE(l.total, 0) <> s.closing_balance
ORDER BY s.tenant_id, s.statement_date, s.statement_id;
