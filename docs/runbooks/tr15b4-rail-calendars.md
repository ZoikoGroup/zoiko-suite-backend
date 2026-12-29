# Runbook: rail calendar profiles and execution-date eligibility (TR-15b4a, TR-15b4b)

**Services:** banking-connector-svc (migration `016`; access-control-svc `000085`) owns the calendar; treasury-svc
(migration `000039`) asks it at approval and release. **Directives:** ZS-FIN-CTO-003 Q4, ZS-FIN-CTO-002 T3. **Record:**
banking-connector `SPEC_DEVIATIONS.md` B19, treasury `SPEC_DEVIATIONS.md` B54. **Changes data:** yes.

Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real dispatch." Until a profile for a
bank and currency is approved, every eligibility answer for it is `calendar_unknown`, so treasury transfers paid from that
bank in that currency can be drafted and submitted for approval but not approved or released (see
[treasury-svc](#treasury-svc-approval-and-release) below).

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

- Retrying with the same `Idempotency-Key` and the same request replays the first answer (`201`, with the header
  `X-Idempotent-Replay: true`). A different request, or a different proposer, under the same key is
  `409 idempotency_mismatch`. If no answer was stored (the service stopped after saving the proposal), the proposal's own
  key still protects it: the same terms return the first proposal (`200`), anything else is `409 idempotency_key_conflict`.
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
| Approve, reject or revoke answers `503 authorization_unavailable` while proposing works | authorization-svc cannot evaluate approval limits: a banking-connector build from before B20 sends no tenant (its log says "delegation operations require a verified tenant scope"), or authorization-svc is down | Deploy a build with B20; otherwise check authorization-svc `/readyz`. Nothing was decided; retry. |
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

## treasury-svc: approval and release

treasury asks the eligibility check as itself (`X-Source-Channel: system`, no principal) about the paying account's
`bank_identifier`, the transfer's currency and its value date. Nobody needs a Banking grant to approve or release.

| Step | Needs | Records |
|---|---|---|
| Approve (`POST /v1/treasury/transfers/{id}/approve`, PENDING_APPROVAL only) | eligible, `value_date_guaranteed` (a future date is fine) | `approval_rail_profile_id/_digest`, on `treasury-transfer.approved` |
| Execute (`POST .../execute`, after the type register and the fee policy) | the approval bound a calendar; asked again: eligible, `due_today` (rail-local, before the cut-off), guaranteed | `dispatch_rail_profile_id/_digest`, on `treasury-transfer.submitted` |
| Resubmit a returned transfer | nothing | both pairs cleared (the database requires it); the next approval and release ask again |

`GET /v1/treasury/transfers/{id}/approval` and `.../execution` show `rail_calendar` (null when none). The release uses the
profile in force at that moment, which may have superseded the approval's; both are recorded.

| Treasury answer | Meaning | Action |
|---|---|---|
| `409 rail_calendar_unknown` | No ACTIVE profile for the paying bank and currency | Banking certifies one (above). The transfer waits; nothing to undo. |
| `409 rail_date_not_covered` | Profiles exist but none covers the value date (stale, or next year's not approved) | Year rollover (above). |
| `409 rail_non_business_day`, `rail_date_in_past` | The calendar refuses the date (weekend, closure, holiday named in the detail; or past rail-local) | The date is never moved: the maker cancels and raises the transfer with another date. |
| `409 rail_cutoff_passed`, `rail_cutoff_unresolvable` | Too late today rail-local, or the cut-off does not exist that day | As above; a wrong cut-off is superseded in Banking. |
| `409 rail_calendar_ambiguous` | Two ACTIVE profiles cover the date | Banking incident (approval prevents it). |
| `409 value_date_not_guaranteed` | The profile says the rail cannot guarantee the value date | Refused until Treasury decides a rule (B54 (b)). |
| `409 execution_date_not_today` | Approved and eligible, but the value date is not today in the rail's time zone | Execute on the value date. |
| `409 rail_calendar_not_bound` | Approved before TR-15b4b (or written around the service) | Cancel and raise again; the new approval binds a calendar. |
| `409 cutoff_unverified` | treasury has no calendar wired, or the transfer has no value date or its paying account no bank identifier | Fix the data (BNK-01 account `bank_identifier`), or raise the transfer with a value date. |
| `503 rail_calendar_unavailable` | banking-connector-svc not answering (3 s, retried on 5xx), or an answer treasury cannot trust | Check `BANKING_CONNECTOR_SERVICE_URL` and banking-connector health; retry. Nothing was approved or released. |

**The rail's day decides (B55, TR-15b4c).** The value date is a day in the paying rail's time zone: the calendar's
`due_today` opens and closes the release (Asia/Tokyo for the 15th: 00:00 to 24:00 Tokyo time, from 15:00 UTC on the
14th). treasury refuses without asking only a date no time zone is on (UTC-12 to UTC+14), so outside 10:00 UTC the day
before to 12:00 UTC the day after:

| Treasury answer | Meaning | Action |
|---|---|---|
| `409 value_date_passed` | The value date is over in every time zone (create, amend, approve, execute) | Cancel and raise the transfer with another date; it is never rolled. |
| `409 value_date_not_reached` | The value date has not started in any time zone (execute) | Execute on the value date. |
| `503 rail_calendar_unavailable` with "does not fit an eligible answer" | The calendar's `local_date` is not today anywhere by treasury's clock, or disagrees with `due_today` | Compare the clocks of treasury and banking-connector (NTP); nothing was approved or released. |

A draft (create, amend) asks no calendar, so it keeps a date that is still today somewhere; the approval asks the rail's.

**Deploy:** run treasury migration `000039` with the release. Before then, have Banking certify the profiles for the banks
and currencies treasury pays from, or approvals stop with `rail_calendar_unknown`. List the transfers that will need
re-approval: `SELECT transfer_id FROM treasury_transfers WHERE status IN ('APPROVED','AUTHORIZED') AND approval_rail_profile_id IS NULL;`
(as the table owner).

## Rollback

`016` down is **refused** once any profile was ever approved (ACTIVE, REVOKED or SUPERSEDED), because those rows are the
evidence payments were checked against. While only PENDING or REJECTED profiles exist, down drops the table and the guard
function. `btree_gist` is left installed. Otherwise fix forward: revoke a wrong profile and propose a correct one.
`000085` down is refused while a bundle or role template names one of the actions.

treasury `000039` down is **refused** once any transfer records a calendar. Before that, roll back the application and the
migration together: the older build approves without a calendar, which the 000039 trigger refuses. After evidence exists,
fix forward.
