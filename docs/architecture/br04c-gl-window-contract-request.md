# BR-04c: what was needed from general-ledger-svc (done)

**Status:** resolved 2026-12-10. This began as a request to another team. There is no separate owner: the change was made
in this repository, together with BR-04c. Kept so the reasoning is on record.

## What was found

- `GET /v1/control-populations/account-postings` already accepts `date_from` and `date_to`. A window needs **no new
  endpoint**. The statement-date-only limit was bank-reconciliation-svc's own client.
- The first draft asked for an `as_of_entry_seq` cut so a window could be re-read identically. **That was wrong and is
  not needed.** `entry_seq` is a `BIGSERIAL`: it is assigned at insert, not at commit, and posting is not serialised, so
  a transaction that committed late can carry a smaller `entry_seq` than one that committed earlier. A cut on it would
  not be sound. And it is not needed: a frozen window is **copied** into this service's own append-only tables
  (migration `000044`), so what a run saw is stored evidence, not something re-derived from the ledger later. The same
  is already true of the as-of book population.

## What changed in general-ledger-svc

`account-postings` records now carry three additive attributes, none part of the watermark digest, so every existing
consumer's hash is unchanged:

| Attribute | Meaning |
|---|---|
| `journal_status` | the journal header's status (`FINALIZED`, `REVERSED`, ...) |
| `reversal_of_journal_id` | on a reversing journal, the journal it reverses |
| `posted_at` | when the journal was posted (UTC, RFC 3339) |

Documented in `docs/architecture/control-population-contract.md`. Test:
`TestAccountPostings_CarryJournalStatusAttribute`. The 200,000-record cap applies per call as before.

## Still not offered

The stable payment identity of D4.1/D4.2 (origin type, origin id, settlement leg, verified aliases) is a separate piece
of work: until it exists a key match is only literal reference equality and a tolerance match is only ever a proposal.
A business-day calendar basis is refused (CALENDAR only).

Design: `docs/architecture/br04c-frozen-candidate-window-design.md`. Runbook: `docs/runbooks/br04c-candidate-window.md`.
