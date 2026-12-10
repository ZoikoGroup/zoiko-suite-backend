# Runbook: BR-17f, outstanding-item clearing rules

Source: CTO decision directive ZS-BNK05-CTO-001 D2 (proposed 2026-12-09; Accounting and Finance Controls sign-off
pending). Migration `000036`. SPEC_DEVIATIONS B52. Related: B45/B46 (certificate manifest and carried items).

## The defect

An outstanding item (a cheque in transit) declared on one day's run is carried forward by later days' balance proofs
and cleared when a later run certifies the match of its journal. Scratch tests showed an item cleared by an
EARLIER-dated run left a day's stored certificate disagreeing with its own history (stored unexplained 0, history 200).

## The rules (all refusals; nothing is loosened)

| Rule | Where it is enforced |
|---|---|
| D2.1 An item is cleared only by a run with a statement date strictly after the declaring run's, same tenant, legal entity and bank account, and still live | `clearReconcilingItems` (service) and trigger `trg_guard_reconciling_item_rules` (database, raw SQL included). Business dates are compared, not timestamps |
| D2.2 A day's proof carries items only from a CERTIFIED run for an earlier date (plus its own run's items); a running, draft, superseded or failed origin is never an input | `computeBalanceProof`. The manifest records, per carried item, `origin_certificate_id` and `origin_manifest_sha256` (the origin as issued), so the fingerprint and the manifest bind the lineage |
| D2.3 No amendment after certification: a pending item cannot be decided once its run is certified, superseded or failed; certification refuses any pending item outright | decide path and trigger `trg_guard_reconciling_item_rules`; `evaluateCertification` returns `reconciling_items_pending` (422) |
| D2.4 No double counting: a journal already matched to a bank line, or already explained by another live item, cannot support a new item; clearance is whole-item at the exact amount | declare path (409 `journal_already_accounted_for`), trigger `trg_guard_reconciling_item_no_double_count` (advisory-locked per journal), the clearing statement's exact-amount predicate |

Clearing stays authoritative and atomic: it happens inside the later run's certification, in the same transaction as its
evidence, so a failed or superseded candidate consumes nothing.

## Behaviour changes callers will see

- Certifying a run that has a pending item now fails 422 `reconciling_items_pending` even when the policy tolerates it.
- An item declared on a run that is not yet certified no longer explains the NEXT day. Certify the declaring day first.
- An earlier-dated (or same-day) run that matches an outstanding item's journal certifies normally but does not clear it.
- Declaring an item for a journal that is matched elsewhere or explained by another live item: 409.

## Before deploying

The triggers judge new writes only. Look for data the new rules would call double counting:

```sql
-- journals explained by more than one live item
SELECT ri.tenant_id, ri.journal_id, count(*)
FROM reconciling_items ri JOIN reconciliation_runs r ON r.run_id = ri.run_id AND r.tenant_id = ri.tenant_id
WHERE ri.status IN ('PENDING_APPROVAL','APPROVED') AND r.status NOT IN ('SUPERSEDED','FAILED')
GROUP BY 1,2 HAVING count(*) > 1;
-- items already cleared by a run not strictly later than the declaring run (history the rule would now refuse)
SELECT ri.reconciling_item_id FROM reconciling_items ri
JOIN reconciliation_runs dr ON dr.run_id = ri.run_id AND dr.tenant_id = ri.tenant_id
JOIN reconciliation_runs cr ON cr.run_id = ri.cleared_by_run_id AND cr.tenant_id = ri.tenant_id
WHERE ri.status = 'CLEARED' AND cr.statement_date <= dr.statement_date;
```
Report counts to Accounting; do not rewrite history.

## Rollback

`000036_item_clearing_rules.down.sql` drops the two triggers; no data is touched. The service-level rules stay in code.

## Not done (needs the owners)

| Gap | Note |
|---|---|
| The approved reconciliation cadence itself (D2.2) | Not defined anywhere; needs Finance Controls. The visible-gap check below needs no cadence, but a day with no statement and no run is invisible without one |
| Partial clearance, split allocations, reversals (D2.4) | Whole-item exact amount only, as the directive requires for the initial release |
| Dependent review when an origin is later superseded | D3 (governed supersession) |
| Sign conventions, cutoff, rounding of the residual (directive "Accounting invariants") | Accounting approval; the exact zero residual is the current rule |

## Predecessor-chain completeness and currency scope (2026-12-10, migration `000046`, B63)

**Chain (D2.2 "do not silently skip missing runs").** `BANKREC_REQUIRE_PREDECESSOR_CHAIN=true` (default false). When a run
carries an item forward from an earlier run, certification is refused with 422 `predecessor_chain_incomplete` if, between the
oldest origin run of a carried item and this run (both exclusive), there is a day for the same legal entity and bank account that has a
statement line or a reconciliation run of any status but no CERTIFIED run. The message lists the days (at most ten) and the
origin date. A run that carries nothing is never judged; another account's days, days before the origin and days after the run
do not count. It needs no cadence because it only judges what this service can see. Remedy: certify (or supersede and
certify) the listed day, then retry; do not skip it.

Turn it on only after checking real data would not be refused:

```sql
-- days with a statement line or a run but no certified run, per account (candidates for refusal)
SELECT d.tenant_id, d.bank_account_id, d.day FROM (
  SELECT tenant_id, bank_account_id, statement_date AS day FROM statement_lines
  UNION SELECT tenant_id, bank_account_id, statement_date FROM reconciliation_runs) d
WHERE NOT EXISTS (SELECT 1 FROM reconciliation_runs r WHERE r.tenant_id = d.tenant_id AND r.bank_account_id = d.bank_account_id
                  AND r.statement_date = d.day AND r.status = 'CERTIFIED');
```

**Currency (D2.1 "same tenant/entity/account/book/currency").** The clearing statement and the transition trigger now also
require the clearing run's statement currency to equal the item's (a legacy population with no recorded currency is not
judged). `000046` only replaces the trigger function; its down restores the `000036` version, no data touched. The directive
also says "book": reconciliation runs carry no book id today (one GL cash account per bank account), so there is nothing to
compare; recorded, not invented.
