-- BR-03a review report (read-only): matches the back-fill found that the old line columns allowed but a match group
-- would not.
--
--   double_claim             a journal or canonical transaction that two (or more) live matches use: one book entry
--                            explaining two bank lines. The confirmed (then earliest) match kept the counterpart; this
--                            row is one of the others. Every match on the counterpart is listed, the keeper included,
--                            so the reviewer sees the whole set.
--   no_counterpart_recorded  a line marked matched with no journal or transaction recorded at all.
--
-- Report only (user decision 2026-12-02, as XC-04 and BR-01b): nothing is re-opened automatically ("No Silent State
-- Change"); a person reviews each one (docs/runbooks/br03a-match-group-review.md) and corrects it through the
-- service's own commands (unmatch with a reason, then a new match). While a flagged match stays live, no new match can
-- claim its counterpart. Run as the migration role: the report must see every tenant (RLS limits the app role).

WITH flagged AS (
    SELECT g.tenant_id, g.match_group_id, g.legacy_issue
    FROM bank_match_groups g
    WHERE g.legacy_issue IS NOT NULL AND g.status IN ('PROPOSED', 'CONFIRMED')
),
claims AS (
    -- Every live match on a counterpart that a flagged double claim uses.
    SELECT DISTINCT f.tenant_id, bk.ref_type, bk.ref_id
    FROM flagged f
    JOIN bank_match_group_book_items bk ON bk.match_group_id = f.match_group_id
    WHERE f.legacy_issue = 'double_claim' AND bk.legacy_double_claim
)
SELECT g.tenant_id::text, 'double_claim' AS issue, c.ref_type, c.ref_id,
       g.match_group_id::text, g.status, bi.statement_line_id::text, g.bank_total::text AS amount,
       bk.legacy_double_claim AS flagged, g.decided_at
FROM claims c
JOIN bank_match_group_book_items bk ON bk.tenant_id = c.tenant_id AND bk.ref_type = c.ref_type AND bk.ref_id = c.ref_id AND bk.active
JOIN bank_match_groups g ON g.match_group_id = bk.match_group_id
JOIN bank_match_group_bank_items bi ON bi.match_group_id = g.match_group_id
UNION ALL
SELECT g.tenant_id::text, 'no_counterpart_recorded', NULL, NULL,
       g.match_group_id::text, g.status, bi.statement_line_id::text, g.bank_total::text, true, g.decided_at
FROM flagged f
JOIN bank_match_groups g ON g.match_group_id = f.match_group_id
JOIN bank_match_group_bank_items bi ON bi.match_group_id = g.match_group_id
WHERE f.legacy_issue = 'no_counterpart_recorded'
ORDER BY 1, 2, 3, 4, 9, 10 NULLS LAST, 5;
