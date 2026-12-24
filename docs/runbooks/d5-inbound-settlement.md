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
  "Value date" here is D5's field `value_date`, which is the transaction's booking date (TR-05c1, banking B17).
- Since migration `015` the record and the event also carry `bank_value_date`: the bank's value date from the statement line,
  absent when the bank gave none (never filled from the booking date). Treasury reads it as the credit leg's date (TR-05c3).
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

## Treasury: a TRANSFER credit as a transfer's credit leg (2026-12-24, TR-05c3, treasury B49, migration `000037`)

Topic `BANK_STATEMENT_EVENTS_TOPIC` (default `zoiko.banking.connector.events`), group `INBOUND_TRANSFER_CREDIT_CONSUMER_GROUP_ID`
(default `treasury-svc-transfer-credits`), inbox consumer `treasury-svc.inbound-transfer-credit`.

| Event | Result |
|---|---|
| confirmed, `TRANSFER`, into a treasury bank account | kept in `treasury_inbound_transfer_credits` exactly as delivered (amount, `booking_date`, `bank_value_date`); nothing is linked |
| confirmed, `TRANSFER`, account treasury does not hold | `not-a-treasury-account`: nothing kept |
| confirmed or reversed, any other classification | ignored before the inbox |
| reversed, `TRANSFER` | kept in `treasury_inbound_transfer_credit_reversals`, also when it arrives first; the credit then evidences nothing |
| same settlement again | duplicate (no-op); with other facts, quarantined |

A malformed message (tenant mismatch, not CREDIT, non-positive or inexact amount, currency, dates) or an entity that is not the
account's is **quarantined** in the inbox (never dropped). A person links a kept credit to a sent transfer:
`POST /v1/treasury/transfers/{id}/legs/credit {settlement_id}` (not the transfer's maker). The transfer's journal posts only when
both legs carry the same bank value date; see `GET /v1/treasury/transfers/{id}/legs` and
`GET /v1/treasury/close-blockers?legal_entity_id=&through=`. Roll back: `000037` down refuses once anything is kept.

## Not built (needs an owner decision)

- GL posting and the accounting treatment of unapplied / unidentified cash.
- (Built 2026-12-11, see "Unidentified-cash triage" below.) The triage workflow commands: previously only the table and aging data existed; there were
  no commands to move a row off `OPEN`. Still no screens.
- Which role holds the three Banking actions (registered by access-control-svc migration `000069`, no role template created).
- Whether reconciliation consumes the receipt or the match (D5.2): this build leaves them independent; neither blocks the other.

## Unidentified-cash triage (2026-12-11, AR migration `001400`, B16 addendum)

The specifications define no triage commands, states or permission names. The directive (D5.3) fixes only this: Treasury owns triage,
AR owns customer investigation and allocation, never assign a fictitious customer, track aging, owner, evidence and escalation. The
states and commands below are engineering's proposal, built to exactly that, and post nothing to the GL.

`OPEN` -> `INVESTIGATING` -> `RESOLVED` (customer identified) or `REFERRED_TO_TREASURY` (unknown credit type, Treasury's case).
`REVERSED` is set by the Banking reversal consumer.

| Command (`POST /internal/v1/ar08/commands/...`) | Permission | Rule |
|---|---|---|
| `assignUnidentifiedCash` `{receipt_id, investigator, note}` | `AR08_UNIDENTIFIED_TRIAGE` (Treasury) | OPEN or INVESTIGATING (reassign); cannot assign to yourself; same assignee again is a no-op |
| `recordUnidentifiedCashFinding` `{receipt_id, note, evidence_id}` | `AR08_UNIDENTIFIED_INVESTIGATE` (AR) | only the assigned investigator; case must be INVESTIGATING |
| `escalateUnidentifiedCash` `{receipt_id, reason}` | `AR08_UNIDENTIFIED_TRIAGE` | OPEN or INVESTIGATING; once only, the first reason stands |
| `resolveUnidentifiedCash` `{receipt_id, resolution, customer_party_id, reason, evidence_id}` | `AR08_UNIDENTIFIED_RESOLVE` (AR) | only the assigned investigator, never the person who triaged; `CUSTOMER_IDENTIFIED` needs a UUID customer with an ACTIVE AR profile (checked, fails closed), a reason and evidence, an unblocked receipt that has no customer yet; `REFERRED_TO_TREASURY` needs a reason and names no customer; retrying the same decision is a no-op |

All commands need `legal_entity_id` and an `Idempotency-Key`; every change appends to `ar08_unidentified_cash_events` and the audit trail.
Query: `GET /internal/v1/ar08/getUnidentifiedCash?legal_entity_id=&status=&escalated=true` (default: OPEN and INVESTIGATING, oldest first,
with `age_days`). No aging threshold is applied; Finance Controls sets those.

Not built: the three permission names are not registered anywhere (AR08 actions are enforced by authorization-svc action type, like the
others); no screens; no automatic escalation by age; what Treasury does with a `REFERRED_TO_TREASURY` case; the GL treatment. A resolved
case leaves the receipt unapplied: applying it is the normal AR-08 flow.

## Wire contract between Banking and AR (2026-12-11)

`services/banking-connector-svc/contracts/events/examples/inbound-settlement.{confirmed,reversed}.example.json` are the events as the
banking outbox really writes them (ids normalized). Banking's `TestInboundSettlement_EmittedEventsMatchTheContractExamples` fails if
what it emits stops having that shape; AR's `TestInbound_BankingContractExamplesAreUnderstood` feeds the same files to the consumer
(receipt created with the exact amount from the bare-number wire form, unidentified triage opened, redelivery deduplicated, reversal
blocks the receipt). To change the event: change the producer, regenerate the examples with
`DUMP_EVENT_EXAMPLES=<dir> go test -tags=integration -run TestInboundSettlement_EmittedEvents ./internal/store/`, normalize the ids to
the fixed ones in the files, and run AR's suite. A renamed field was checked to break both tests.
