# BR-04c contract request to general-ledger-svc: a reproducible candidate window

**From:** bank-reconciliation-svc (BNK-05)
**To:** general-ledger-svc owners
**Why now:** CTO directive ZS-BNK05-CTO-001 D4.4 asks for a frozen candidate window, kept apart from the as-of
balance population, so a bank line can be matched to a posting dated a few days either side. That is BR-04c.
**Status:** a request, not a change. Nothing is built on either side. Design note:
`docs/architecture/br04c-frozen-candidate-window-design.md`.

## What already works (no change asked)

`GET /v1/control-populations/account-postings` already accepts `date_from` and `date_to` (inclusive transaction-date
window), `account_codes`, `legal_entity_id`, `normal_balance`, `limit` and `cursor`. It returns one record per posted
ledger entry with `record_id`, `reference`, signed `amount`, `currency`, `date` and attributes (`account_code`,
`journal_id`, `fiscal_period`, `book_id`), plus a whole-set `watermark` (row count, max `entry_seq`, max `journal_seq`,
md5 of the ordered set) and declared totals, all read in one REPEATABLE READ snapshot.

So BR-04c does **not** need a new endpoint to *read* a window. bank-reconciliation-svc's own client currently asks for
one statement date only; widening that is our change, not yours.

## What is missing

### 1. A reproducible "as known at" cut (needed)

D4.4 says a window is frozen "with hashes, source versions and boundary dates" and must "never retrospectively clear
an earlier certificate". Today the window is read as of *now*: a posting booked later with a transaction date inside
the window appears in a re-read and changes the md5, so two reads of the same window at different times disagree and
we cannot prove what a run saw.

**Request:** an optional `as_of_entry_seq=<n>` parameter (an integer, the `max entry_seq` from an earlier watermark)
that excludes entries with `entry_seq > n`. With it, re-reading a window we froze returns the same records and the same
md5, whatever has been posted since. Without it, behaviour is unchanged.

Question for you: is `entry_seq` strictly increasing in commit order for a tenant, with no gaps filled in later? The
cut is only sound if a later-committed entry can never receive a smaller `entry_seq`. If it can, tell us what you
would offer instead (a commit timestamp, or a posted-at column).

### 2. Posting time in the record (needed for audit, small)

Records carry the transaction date but not when the entry was posted. We need to show a reviewer "this candidate was
posted on X, after/before the statement date". Request: add `posted_at` (UTC timestamp) to `attributes`. Additive.

### 3. Reversals (confirm, no change expected)

The population reports reversed journals' entries and their offsetting reversal entries "as-is", and the consumer
nets them. For a candidate window we will drop a journal whose entries net to zero for the cash account. Please
confirm that a reversal entry always references the journal it reverses in a way the consumer can see (the `reference`
or an attribute), so we can net them reliably. If not, we need an attribute such as `reverses_journal_id`.

### 4. Size (confirm)

The 200,000-record cap applies to the window as it does today. A tolerance of N days on one cash account is a few days
of postings, well inside it. Confirm the cap is per call, not per tenant per day.

## Out of scope here (separate contract, D4.1/D4.2)

The stable payment identity (origin type, origin id, settlement leg, verified provider/bank aliases) that would make a
**reference** match authoritative is Treasury/Payments and GL's contract under D4.1/D4.2. Today `reference` is the
journal header's `source_event_id`. BR-04c does not depend on it: a tolerance match is only ever a *proposal* for a
human. The calendar (business-day) basis in D4.4 needs a business-calendar source nobody has offered yet; until then
we support the CALENDAR basis only and refuse BUSINESS (already so in the BR-04a pin).

## What we will do on our side

- Add a window read (statement date minus N to plus N days, N from the pinned governed tolerance) and freeze it with
  its watermark, hash and boundary dates (design note).
- Pass `as_of_entry_seq` when re-reading, once it exists. Until it does, BR-04c stays unbuilt: freezing without the cut
  would give us a hash we cannot reproduce.

## Needed back

1. Yes or no on `as_of_entry_seq` and on `posted_at`, and the answer to the `entry_seq` ordering question.
2. The reversal linkage (item 3).
3. An owner and a rough date. Nothing on our side starts before the answer to item 1.
