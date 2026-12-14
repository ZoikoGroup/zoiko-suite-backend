# Runbook: BR-11b bank side cutover (`BANK_SIDE_SOURCE=bnk03`)

**Service:** bank-reconciliation-svc (BNK-05), reading from banking-connector-svc (BNK-03)
**When:** once per environment, when bank reconciliation should stop using its own statement-line register and use
BNK-03's accepted statements instead.
**Changes data:** the flag changes no existing data. After it, freezing a run writes projected BNK-03 lines into
`statement_lines` (`source_system = 'banking-connector-svc'`).

## Why

BNK-03 owns statement evidence, balances, source ids and the import watermark (Banking spec authority table, §9).
Before BR-11b, BNK-05 reconciled against lines posted to its own `POST /v1/statement-lines` register. Those lines had no
BNK-03 statement id, and the same bank line could be posted twice under new correlation ids. In `bnk03` mode a
freeze reads the one ACCEPTED BNK-03 statement for the run's account and date, and the register route returns 410.

> **BR-02b (balance proof):** once a release containing BR-02b is deployed, a run frozen in `legacy` mode can no
> longer be certified (`balance_not_proven`, 422): the register has no statement balances, so the balance proof
> can't be evaluated, and ZS-CONTROL-001 never treats an untested assertion as a pass. financial-close-svc's bank
> reconciliation gate then blocks period close. Switch the environment to `bnk03` **before** deploying BR-02b.
> Certificates issued earlier are unaffected.

## Before switching

1. **banking-connector-svc** is deployed with the `bank-statement-lines` population and the `date_from` / `date_to`
   params (BR-11b). Check with a read as a test principal:
   `GET /v1/control-populations/bank-statement-lines?legal_entity_id=…&bank_account_id=…&period_end=…`.
   Freezing in `bnk03` mode also reads the cash account's balance at the statement date from general-ledger-svc
   (`account-balances`), as the freezer.
   **The ids must be the same on both sides.** bank-reconciliation-svc keys runs by `legal_entity_id` and
   `bank_account_id` as UUIDs and asks BNK-03 for exactly those values. banking-connector-svc accepts any
   `[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}` id. If BNK-03's connections carry other identifiers (for example `le-101`),
   every freeze fails closed with 422 `statement_missing`. Confirm that the connection's `legal_entity_id` and
   `bank_account_id` are the BNK-01 UUIDs the runs use before switching.
2. **Permissions.** Every principal who freezes runs needs `BANKING_CONTROL_POPULATION_READ` for the entity, in
   addition to `GL_CONTROL_POPULATION_READ` (BR-02a) and the freeze action. These are not seeded in
   authorization-svc yet, so grant them deliberately.
3. **Runs must name their cash account.** In `bnk03` mode a run without `gl_cash_account_code` cannot be frozen
   (422 `cash_account_unknown`), because there are no register lines to derive it from. List the open runs that
   lack it:
   ```sql
   SELECT run_id, legal_entity_id, bank_account_id, statement_date, status
   FROM reconciliation_runs
   WHERE population_id IS NULL AND (gl_cash_account_code IS NULL OR gl_cash_account_code = '');
   ```
4. **In-flight runs.** A run that is already frozen keeps its legacy population whatever the flag says (freezing is
   idempotent). A run that is **not yet frozen** will be frozen from BNK-03 after the switch, and its register lines
   will be ignored, because the two sources never mix. Freeze (or cancel) the runs you want reconciled against the
   register first, using the query above without the cash-account condition.
5. **BNK-03 has the statements.** For each account and date you will reconcile next, BNK-03 should have exactly one
   ACCEPTED statement. Statements still RECEIVED/VALIDATING return 409 `statement_not_accepted`. Two ACCEPTED
   statements return 409 `statement_ambiguous`, which must be resolved in BNK-03, not here.

## Switch

1. Set `BANK_SIDE_SOURCE=bnk03` on bank-reconciliation-svc (compose `deployments/docker-compose.yml`, k8s
   `deployments/kubernetes/manifests/22-app-bank-reconciliation.yaml`) and roll it out. Any value other than `legacy`
   or `bnk03` stops the service at startup.
2. Check: `POST /v1/statement-lines` now answers 410 `statement_lines_owned_by_bnk03`.
3. Freeze one run and check its population:
   ```sql
   SELECT population_id, bank_source, bank_statement_id, bank_source_watermark, bank_excluded_statements
   FROM reconciliation_populations WHERE run_id = '<run>';
   ```
   `bank_source` is `BNK-03`, the statement id is the ACCEPTED statement, and excluded statements (QUARANTINED /
   REJECTED) are listed with their line counts.

## What each refusal means

| Response | Meaning | Action |
|---|---|---|
| 422 `statement_missing` | BNK-03 has no statement for the account and date | ingest it in BNK-03 |
| 409 `statement_not_accepted` | the statement is still RECEIVED/VALIDATING | wait for BNK-03 to decide, retry |
| 409 `statement_ambiguous` | more than one ACCEPTED statement for the day | resolve in BNK-03 (quarantine the wrong one) |
| 409 `bank_projection_conflict` | a line BNK-03 reports now differs from the one already projected | investigate in BNK-03: accepted evidence changed |
| 422 `cash_account_unknown` | the run has no `gl_cash_account_code` | start a new run with it |
| 403 `bank_source_forbidden` | the freezer lacks `BANKING_CONTROL_POPULATION_READ` | grant it, or have someone who holds it freeze |
| 502 `bank_source_inconsistent` | BNK-03's two reads disagree, or a record is out of scope or malformed | retry; if it persists, raise with banking-connector owners |
| 503 `bank_source_unavailable` | banking-connector-svc is unreachable | retry when it is back |
| 502 `bank_source_inconsistent` (opening + lines ≠ closing) | the statement BNK-03 accepted doesn't add up | raise with banking-connector owners (XC-04 guard should have stopped it) |
| 503/502/403 `book_source_*` on freeze | general-ledger-svc can't give the cash balance at the statement date | as for the book population (BR-02a) |

Nothing is frozen in any of these cases.

## Certification: the balance proof (BR-02b)

`GET /v1/reconciliation-runs/{run_id}/balance-proof` shows closing balance, book balance, the open approved
reconciling items and the unexplained difference before you certify.

| Response at certify | Meaning | Action |
|---|---|---|
| 422 `balance_unexplained_difference` | closing ≠ book balance after approved open items (the message gives the figures) | find the missing or duplicate posting (often dated outside the statement day), correct it in the ledger, or declare and approve the timing difference as a reconciling item; then reperform if the books changed |
| 422 `balance_not_proven` (`no_statement_balances`) | the run was frozen in legacy mode or before BR-02b | reperform the run in `bnk03` mode |
| 422 `balance_not_proven` (`book_balance_in_other_currency` / `reconciling_item_in_other_currency`) | amounts in another currency on the cash account | correct the postings; there is no FX basis to compare them |

## Rolling back

Set `BANK_SIDE_SOURCE=legacy` again. Populations already frozen from BNK-03 stay as they are. New freezes read the
register again and ignore projected lines, and the register route is open again. Do **not** roll back migration
000022: it refuses while BNK-03-sourced lines or populations exist, because that would destroy evidence.
