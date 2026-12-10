# Runbook: D5 inbound receipts (inbound settlement -> AR-08 receipt)

**Services:** banking-connector-svc (BNK-04/05 side, migration `014`) and accounts-receivable-svc (AR-08, migration `001300`).
**Directive:** ZS-BNK05-CTO-001 D5. **Changes data:** yes, both services. Nothing happens automatically: Banking records a settlement
only when a caller with the grant asks, and AR consumes the events only when `AR_INBOUND_SETTLEMENT_ENABLED=true`.

## The chain and who owns each state

| State | Owner | Where it lives |
|---|---|---|
| Settlement (a final bank credit, classified) | Banking | `bank_inbound_settlements` |
| Receipt | AR-08 | `ar08_receipts` (created or linked from the settlement event only) |
| Posting | General ledger, via the approved accounting contract, when a receipt is *applied* | not built here |
| Match, certification | BNK-05 reconciliation | unchanged |
| Application | AR-08 | unchanged |

BNK-05 never posts to the GL. **The accounting treatment of unapplied / unidentified cash (suspense account, timing) is not
decided and no posting is invented. It needs Accounting sign-off.**

## Banking: confirm a settlement

`POST /v1/banking/inbound-settlements` (`BANKING_INBOUND_SETTLEMENT_CONFIRM`, per legal entity, Idempotency-Key not required: the
record is idempotent on the canonical transaction). Body: `transaction_id`, `classification`
(`CUSTOMER_RECEIPT|TRANSFER|FINANCING|INTEREST|REFUND|OTHER`), optional `customer_reference`.

- Only a NORMALIZED transaction on an ACCEPTED statement with a positive amount confirms (`422`; the body names the reason).
- 201 when recorded now, 200 with the stored record on a retry; a retry with a different classification or reference is `409`.
- The same bank event arriving as a second canonical transaction (a re-ingested statement) is recorded as a `DUPLICATE` row
  pointing at the first, emits no event, and counts no cash twice. The business key is tenant, account, currency, exact amount,
  value date and the bank's own reference; without a bank reference there is no business key beyond the transaction.
- A `CUSTOMER_RECEIPT` with no `customer_reference` is recorded `UNIDENTIFIED`.
- The event `com.zoikosuite.banking.inbound-settlement.confirmed` (legacy `banking.inbound-settlement.confirmed`) is queued in the
  same transaction (outbox). Schema: `contracts/events/banking.inbound-settlement.confirmed.schema.json`.

Reverse: `POST /v1/banking/inbound-settlements/{id}/reverse` (`BANKING_INBOUND_SETTLEMENT_REVERSE`). A linked compensating record,
never an edit; the reverser must differ from the confirmer (`403`); a `DUPLICATE` is not reversible; a retry returns the existing
reversal. Event `...inbound-settlement.reversed`.

## AR: what the consumer does

Topic `AR_INBOUND_SETTLEMENT_TOPICS` (default `zoiko.banking.connector.events`), group `AR_INBOUND_SETTLEMENT_GROUP_ID`.

| Event | Result (`ar08_inbound_inbox.outcome`) |
|---|---|
| confirmed, `CUSTOMER_RECEIPT` | `RECEIPTED` new receipt; or `LINKED` when that bank transaction already had a receipt (no second receipt; blocked with `SETTLEMENT_MISMATCH` if amount, currency or entity disagree) |
| confirmed, any other classification | `NOT_AR_CASH`: recorded, no receipt |
| confirmed, customer missing or not a party id | receipt with **no customer** + an `ar08_unidentified_cash` triage row (`OPEN`). A customer is never guessed |
| reversed, receipt unapplied | `REVERSED`: receipt `blocked` with a control exception (never deleted), triage closed `REVERSED` |
| reversed, receipt already applied | `REVERSED_APPLIED`: blocked + `APPLIED_RECEIPT_REVERSED`; the application is **not** unwound, a person with unapply authority must |
| reversed before its confirmation | `REVERSAL_FIRST`, then the confirmation gives `REVERSED_BEFORE_CONFIRMATION` and no receipt |
| same event id again | `DUPLICATE`; same settlement under another event id: `NOOP` |
| another settlement already owns the business key or bank transaction | `CONFLICT`: nothing created, logged at error level |

A malformed message (not JSON, no event id, tenant mismatch, non-positive amount, DEBIT, unknown classification) or one that
still fails after 8 attempts is **parked** in `ar08_inbound_dead_letters` (never dropped) and then committed. If it cannot be parked
it is left uncommitted and re-read.

## Operating it

- **Find what happened to an event:** `SELECT outcome FROM ar08_inbound_inbox WHERE tenant_id=... AND event_id=...`.
- **Cash stuck unidentified:** `SELECT * FROM ar08_unidentified_cash WHERE status IN ('OPEN','INVESTIGATING') ORDER BY opened_at`
  (aging is read from `opened_at`; no age threshold is hardcoded).
- **Dead letters:** `SELECT dead_letter_id, reason, attempts FROM ar08_inbound_dead_letters WHERE status='OPEN'`. After fixing the
  cause call `Inbound.ReplayDeadLetters` (idempotent by event id). A malformed message stays OPEN: fix it at the source.
- **Roll back:** migrations `014` (Banking) and `001300` (AR) have down scripts; both refuse nothing, so first set
  `AR_INBOUND_SETTLEMENT_ENABLED=false` and drain. Receipts already created stay (they are AR-08 receipts).

## Not built (needs an owner decision)

- GL posting and the accounting treatment of unapplied / unidentified cash.
- The triage workflow commands (Treasury assigns, AR investigates, resolves): the table, statuses and aging data exist; there are
  no commands or screens to move a row off `OPEN` yet.
- Which role holds the three Banking actions (registered by access-control-svc migration `000069`, no role template created).
- Whether reconciliation consumes the receipt or the match (D5.2): this build leaves them independent; neither blocks the other.
