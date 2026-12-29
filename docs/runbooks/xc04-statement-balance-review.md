# Runbook: XC-04 statement balance review (report only)

**Service:** banking-connector-svc (BNK-03 statement ingestion)
**When:** once, after migration `013_exact_statement_money` is deployed in an environment, and again on request.
**Changes data:** no. This is a read-only review. Nothing here quarantines, edits or deletes a statement.

## Why

Before XC-04, banking-connector-svc handled statement money as binary floats:

- the BNK-03 guard compared `opening + Σlines` with `closing` within a 0.005 tolerance, so real sub-cent differences
  (for example 4 fils on a BHD statement) were **accepted**;
- ingestion cast line amounts through `float8`, and Postgres converts that to `numeric` with 15 significant digits,
  so large figures were **stored altered** (98,765,432,109,876.53 became …876.50);
- `NUMERIC(18,4)` **rounded a fifth decimal** (0.00001 became 0.0000).

XC-04 makes new statements exact. Existing rows were deliberately **not** rewritten or re-quarantined: accepted bank
evidence changing state automatically would itself be a silent state change (Back-end Architecture §2.10 "No Silent
State Change"; BNK-03 "Reprocessing never changes original source evidence"). Instead, a person reviews them.

## Steps

1. Connect to the banking-connector database as the **migration role** (the report must see every tenant; the
   application role is limited by RLS).
2. Run `services/banking-connector-svc/deployments/reports/xc04_statement_balance_identity.sql`. It lists every
   statement that is not QUARANTINED/REJECTED whose stored figures fail `opening + Σlines = closing` exactly, with
   the difference and the raw-file reference.
3. For each row, open the raw statement file (`raw_file_document_id` in document-vault-svc; verify it against
   `raw_file_checksum_sha256`) and compare the bank's own opening, closing and line figures with the stored ones:
   - **Raw file balances, stored figures differ** (altered at ingestion): the stored evidence is wrong. Record the
     finding; correct it through BNK-03's controlled path (quarantine, then reprocess or re-ingest from the raw
     file), never by editing rows.
   - **Raw file itself doesn't balance** (the bank sent an inconsistent statement that the old tolerance accepted):
     quarantine it through the BNK-03 quarantine command with the reason, and raise it with the bank.
   - **No raw file** (legacy rows, or the header-only route, XC-05): treat as unverified evidence; escalate to the
     treasury owner for a decision.
4. Record each decision (statement id, finding, action, who, when) in the review log of the change ticket.

## Limits

- A statement whose figures were altered at ingestion **but still add up** can't be found from the database; only
  a comparison with the raw file shows it. If the review finds any altered statement, extend the review to every
  statement with a raw file for that connection and period.
- Downstream consumers that already used an affected balance (treasury cash position, XC-06; bank reconciliation
  after BR-11) are not corrected by this review; list them in the ticket.

## Tested

`TestXC04_ReviewReportFindsUnbalancedLiveStatements` runs this exact SQL file: it lists an unbalanced live
statement with its exact difference, skips balanced and quarantined ones, and changes nothing.
