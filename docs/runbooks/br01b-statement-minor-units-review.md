# Runbook: BR-01b statement minor-units review (report only)

**Service:** banking-connector-svc (BNK-03 statement ingestion)
**When:** once, after the BR-01b release is deployed in an environment, and again on request.
**Changes data:** no. This is a read-only review. Nothing here quarantines, edits or deletes a statement.

## Why

A bank statement records cash that actually moved, so every line amount and both balances must have no more decimals
than the account currency's ISO 4217 minor unit (USD 2, JPY 0, BHD 3, CLF 4), and every line must be in the account
currency. Since BR-01b, `ValidateStatement` checks this against currency-registry-svc (REF-02) on the statement date
and quarantines a statement that fails, with the reason.

Statements stored earlier were accepted without that check. A USD statement with lines `+250.005` and `-0.005` still
adds up (XC-04's identity passes), but its lines can never match a ledger entry (general-ledger-svc refuses amounts
finer than the currency) and a bank reconciliation over it can never prove its balance (BR-02b). Those statements are
deliberately **not** re-quarantined automatically: accepted bank evidence changing state on its own would be a silent
state change (Back-end Architecture §2.10 "No Silent State Change"; BNK-03 "Reprocessing never changes original source
evidence"). A person reviews them instead.

## Steps

1. Export the minor units from currency-registry-svc as one JSON object, currency code to minor unit, for example:
   ```sh
   curl -s 'http://currency-registry-svc:8172/v1/currencies?limit=500' \
     | jq -c '.items | map(select(.minor_unit != null) | {(.alpha_code): .minor_unit.minor_unit}) | add'
   ```
   The list is paged (`items`, at most 500 per page, which covers ISO 4217); no status filter, so a since-retired
   currency is still judged by its real units. Check the result covers every currency your bank accounts use. Units in force *today* are what this gives; if a
   currency's minor unit changed during the period under review, review its statements against the units in force
   on their dates (`GET /v1/currencies/{code}/minor-unit-versions`).
2. Connect to the banking-connector database as the **migration role** (the report must see every tenant; the
   application role is limited by RLS) and run
   ```sh
   psql -v minor_units='<the JSON object>' -f services/banking-connector-svc/deployments/reports/br01b_statement_minor_units.sql
   ```
   It lists every statement that is not QUARANTINED/REJECTED with one row per problem: a balance or line with too
   many decimals, a line in another currency, or a currency missing from your export (fix the export and rerun).
3. For each statement, open the raw statement file (`raw_file_document_id` in document-vault-svc; verify it against
   `raw_file_checksum_sha256`) and compare the bank's own figures with the stored ones:
   - **The raw file has the correct figures; the stored ones differ** (a parser or mapping fault): the stored evidence
     is wrong. Quarantine the statement through the BNK-03 quarantine command with the reason, then reprocess or
     re-ingest from the raw file. Never edit rows.
   - **The raw file itself has the impossible figures** (the bank sent them): quarantine it with the reason and raise
     it with the bank.
   - **No raw file** (header-only legacy route, XC-05): treat as unverified; escalate to the treasury owner.
4. If a quarantined statement was already used downstream, list those uses in the change ticket: bank
   reconciliations certified on it (BR-02b certificates name the statement through their run's population), and
   treasury cash positions (XC-06). This review does not correct them.
5. Record each decision (statement id, problem, action, who, when) in the review log of the change ticket.

## Limits

- The report compares with the units you export; it can't tell a figure the bank really sent from one the parser
  produced. Only the raw file can.
- A statement whose figures were altered at ingestion but still fit the currency can't be found this way (see the
  XC-04 review for the balance identity).

## Tested

`TestBR01b_ReviewReport` runs this exact SQL file: it lists an over-precise accepted statement line by line, flags a
currency missing from the supplied units, skips valid and quarantined statements, and changes nothing.
