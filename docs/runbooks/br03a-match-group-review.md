# Runbook: BR-03a match group review (report only)

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, after migration `000024_bank_match_groups` is deployed in an environment, and again on request.
**Changes data:** no. The report is read-only; corrections go through the service's own commands.

## Why

Before BR-03a a match was a few columns on one statement line. Nothing stopped two bank lines from being matched to
the same journal (or BNK-04 transaction), so one book entry could explain two bank lines: for example a customer who
paid twice, with only one receipt booked, looked fully reconciled.

Migration 000024 turns every existing match into a `BankMatchGroup` and, from then on, the database refuses a second
live claim on a journal or transaction. Existing double claims were deliberately **not** re-opened (user decision
2026-12-02, "No Silent State Change"): the back-fill kept them, marked every match after the first
`legacy_issue = 'double_claim'`, and no new match can claim that counterpart while any of them is live. A line marked
matched with no counterpart recorded at all is marked `no_counterpart_recorded`.

## Steps

1. Connect to the bank-reconciliation database as the **migration role** (the report must see every tenant) and run
   `services/bank-reconciliation-svc/deployments/reports/br03a_match_group_legacy_issues.sql`.
   - `double_claim`: one row per live match on the counterpart, the one that kept it (`flagged = false`) included.
   - `no_counterpart_recorded`: one row per such match.
2. For each double claim, open each statement line and the journal (general-ledger-svc) or transaction
   (banking-connector-svc) and decide which bank line the book entry really belongs to:
   - **One line is right:** reverse the other match(es) with
     `POST /v1/statement-lines/{id}/unmatch` and a reason (the reversal is kept as history). The released line goes
     back to the exception queue; find its real counterpart, or have the missing entry booked through accounting
     (ZS-CONTROL-001 §14: unidentified bank transactions go to suspense/clearing), then match it.
   - **Neither is right:** reverse both and rematch.
3. For each `no_counterpart_recorded`: reverse it with a reason and rematch the line properly.
4. If an affected line was in a **certified** run, record that run in the change ticket: its certificate was issued
   on the old data. Correcting it is a reperformance of the run (supersede), not an edit (late-data handling, A8).
5. Rerun the report until it is empty (or every remaining row has an owner and due date in the ticket).

## Limits

- The report shows what the old data recorded; whether a match was right needs the source documents.
- Reversing a match changes the next certification of that day, not past certificates.

## Tested

`TestMatchGroup_BackfillAndLegacyIssues` and `TestMatchGroup_ReportListsDoubleClaims` back-fill every old shape, run
this exact SQL file, check it lists the double claims and the bare match, and check it changes nothing.
