# Runbook: rail calendar profiles and execution-date eligibility (TR-15b4a)

**Service:** banking-connector-svc (migration `016`; access-control-svc `000085`). **Directives:** ZS-FIN-CTO-003 Q4,
ZS-FIN-CTO-002 T3. **Record:** banking-connector `SPEC_DEVIATIONS.md` B19. **Changes data:** yes, banking-connector only.

Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real dispatch." Until a profile for a
bank and currency is approved, every eligibility answer for it is `calendar_unknown`. treasury-svc starts asking at approval
and dispatch in TR-15b4b. Until then treasury still refuses every dispatch with `cutoff_unverified`.

## What a profile is

A profile is the certified calendar for the payments **one bank** (the BNK-01 account's `bank_identifier`) makes in **one
currency**:

| Field | Meaning |
|---|---|
| `rail_code` | The scheme the bank uses, e.g. `FPS`, `BACS`, `SEPA_SCT`, `CHAPS`. It is descriptive for now: the key is bank + currency (B19 (1)). |
| `availability` | `BUSINESS_DAYS`: runs on the pinned calendar's business days, until the cut-off. `ALWAYS`: 24/7, with no weekends, holidays or cut-off. |
| `timezone` | IANA name of the rail's clock (`Europe/London`, `America/New_York`). The cut-off, "today" and DST all use it. |
| `cutoff_time` | `HH:MM`, rail-local. A payment due today is refused **at** and after this minute. |
| `value_date_guaranteed` | Whether the rail guarantees the requested value date. Required; it is never assumed. |
| `holiday_calendar_code/version/digest` | The **published** REF-10 calendar version (jurisdiction-rules-svc) whose holidays and weekend apply. |
| `closure_dates` | Exceptional closures the REF-10 calendar does not list (a scheme outage day, a bank's own closure). Must fall inside the window. |
| `effective_from` / `effective_to` | The certified window. Outside it the answer is `date_not_covered`, never a guess. |
| `evidence_ref`, `reason` | The bank or scheme notice the facts come from, and why the profile is being proposed. |

## Before proposing: pin the REF-10 holiday calendar

1. Find the version: `GET /v1/calendars/{code}/versions` on jurisdiction-rules-svc, then
   `GET /v1/calendars/{code}/versions/{n}`. Note its `content_digest`.
2. It must be `PUBLISHED`. A DRAFT is refused (`422 holiday_calendar_mismatch`). Calendar owners publish with
   `POST /v1/admin/calendars/{code}/versions/{n}/publish`.
3. Its `effective_from` must be on or before the profile's `effective_from`.
4. It must list holidays through the **year of the profile's `effective_to`**. A version whose last holiday is in 2027 cannot
   certify a profile that runs into 2028; ask the calendar owner for a version that lists the next year first.

The service reads that version itself when you propose, and refuses the proposal if the code, version or digest differs
from what you declared. It stores a snapshot of exactly that version. Later REF-10 changes never alter an approved profile:
to apply a new REF-10 version, propose a new profile that supersedes the old one.

## Propose, approve, supersede, revoke

| Step | Route | Permission (platform scope) |
|---|---|---|
| Propose | `POST /v1/banking/rail-calendars` with an `Idempotency-Key` header | `BANKING_RAIL_CALENDAR_MANAGE` |
| Approve / reject | `POST /v1/banking/rail-calendars/{id}/approve` `{"note"}` / `.../reject` `{"note"}` (note required) | `BANKING_RAIL_CALENDAR_APPROVE` |
| Revoke | `POST /v1/banking/rail-calendars/{id}/revoke` `{"reason"}` (required) | `BANKING_RAIL_CALENDAR_APPROVE` |
| Read | `GET /v1/banking/rail-calendars[?bank_identifier=&currency_code=&status=]`, `GET .../{id}` | `BANKING_RAIL_CALENDAR_READ` |

Example proposal (a GBP Faster Payments profile for 2027):

```json
{"bank_identifier": "BANKGB2L", "currency_code": "GBP", "rail_code": "FPS", "availability": "BUSINESS_DAYS",
 "timezone": "Europe/London", "cutoff_time": "15:30", "value_date_guaranteed": true,
 "holiday_calendar_code": "GB-EAW", "holiday_calendar_version": 3, "holiday_calendar_digest": "sha256:...",
 "closure_dates": [], "effective_from": "2027-01-01", "effective_to": "2027-12-31",
 "evidence_ref": "Bank notice 2026-11 cut-off schedule", "reason": "2027 calendar"}
```

- Retrying with the same `Idempotency-Key` and the same terms returns the first proposal (`200`). Different terms, or a
  different proposer, under the same key is `409 idempotency_key_conflict`.
- The approver must not be the proposer (`403 self_approval_forbidden`). The database enforces this too.
- Only one ACTIVE profile per bank and currency may cover a date. Approving one whose window overlaps an ACTIVE profile is
  `409 rail_calendar_overlap`, and the detail names the profile in the way.
- **To change anything** (cut-off, closures, a new REF-10 version, a corrected window), propose a new profile with
  `supersedes_profile_id` set to the ACTIVE one it replaces. On approval, in the same transaction, the old one becomes
  `SUPERSEDED` and the new one `ACTIVE`. The supersede target must be ACTIVE for the same bank and currency
  (`409 rail_calendar_supersede_invalid`). This is checked at proposal and again at approval.
- **To stop a calendar** (the bank withdrew the facts), revoke it. From then on its dates answer `calendar_unknown` or
  `date_not_covered`, which means no dispatch. Revoking is not undone; propose a new profile instead.

### Year rollover (do this before the window ends)

A profile's window is finite, so the day after `effective_to` answers `date_not_covered` and dispatch stops. Well before
the end of the year:

1. Get the next year's REF-10 version published.
2. Propose the next profile with `effective_from` the day after the current `effective_to`. Adjacent windows don't overlap,
   so no supersession is needed.
3. Get it approved.

Payments with a future value date are refused at approval when no profile covers that date yet, so approve next year's
profile early enough.

## The eligibility check

`GET /v1/banking/rail-calendars/eligibility?bank_identifier=BANKGB2L&currency_code=GBP&execution_date=2027-05-03`

The answer is always `200` with a decision, and `Cache-Control: no-store`. A refused date is an answer, never moved to another
date. Checks run in this order and the first failure is the reason:

| `reason` | When |
|---|---|
| `calendar_unknown` | No ACTIVE profile exists for this bank and currency. |
| `date_not_covered` | ACTIVE profiles exist, but none is certified for this date (stale or not yet started). |
| `calendar_ambiguous` | More than one ACTIVE profile covers the date. Approval prevents this; treat it as an incident. |
| `date_in_past` | Before today **in the rail's time zone**. |
| `non_business_day` | `non_business` is `CLOSURE`, `WEEKEND` or `HOLIDAY` (with `holiday_name`). |
| `cutoff_unresolvable` | The cut-off clock time does not exist that day (a DST gap). Re-propose with a cut-off that exists. |
| `cutoff_passed` | The date is today (rail-local) and it is at or after the cut-off. |

When eligible, the answer also carries `due_today` (the date is today, rail-local; dispatch needs this), `cutoff_at` (UTC
instant), `value_date_guaranteed`, `profile_id`, `profile_digest` and the REF-10 `holiday_calendar` applied. When a cut-off
clock time happens twice (DST fall-back), the earlier instant counts.

The clock is the service's own. A caller cannot ask "as of" another time.

## Failure modes

| Symptom | Cause | Action |
|---|---|---|
| Propose answers `503 holiday_calendar_unavailable` | jurisdiction-rules-svc unreachable or answered garbage (3 s timeout) | Check `JURISDICTION_RULES_URL` and jurisdiction-rules-svc health. Nothing was written; retry with the same key. Approved profiles are unaffected: eligibility never calls REF-10. |
| Propose answers `422 holiday_calendar_not_found` | That code/version does not exist | Check the code and version. |
| Propose answers `422 holiday_calendar_mismatch` | Not PUBLISHED, digest differs, the version starts after the profile, or its holidays stop before the profile's last year | Read the detail. Fix the declaration or get the right version published. |
| Every dispatch for a bank refused `date_not_covered` from 1 January | The year rollover was missed | Propose and approve the next profile (above). |
| `cutoff_passed` earlier or later than expected | The cut-off is rail-local in `timezone` | Read `cutoff_at` (UTC) in the answer. If the bank's cut-off really changed, supersede the profile. |

## Deploy

1. Run banking-connector migration `016`. It creates the `btree_gist` extension if missing, which needs a role allowed to
   create extensions (the migration role).
2. Run access-control-svc migration `000085` (the three actions), then assign them to roles. Who holds them is a role-design
   decision (Round 2: Banking Operations maintains the certified facts, Treasury/Accounting approve). No role template is
   shipped.
3. Set `JURISDICTION_RULES_URL` (default `http://jurisdiction-rules-svc:8082`).
4. Time zones come from the binary (`time/tzdata` is embedded), so the container needs no zoneinfo package. A tz database
   change (a country changes its DST rule) ships with a Go release, so rebuild on Go patch releases.

## Rollback

`016` down is **refused** once any profile was ever approved (ACTIVE, REVOKED or SUPERSEDED), because those rows are the
evidence payments were checked against. While only PENDING or REJECTED profiles exist, down drops the table and the guard
function. `btree_gist` is left installed. Otherwise fix forward: revoke a wrong profile and propose a correct one.
`000085` down is refused while a bundle or role template names one of the actions.
