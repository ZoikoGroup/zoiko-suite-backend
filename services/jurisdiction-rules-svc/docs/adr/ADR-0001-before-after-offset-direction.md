# ADR-0001: Explicit BEFORE/AFTER offset direction (deadline rule schema v2)

- Status: Proposed (implemented, awaiting legal and CTO review of the conventions below)
- Date: 2026-12-19
- Source: CTO decision directive Q7
- Service: jurisdiction-rules-svc
- Migration: `000039_deadline_rule_schema_v2`

## Context

Obligation rules state a due date as an anchor plus an offset in months and days
(`offset_months`, `offset_days`, `offset_to_month_end`) with an optional
business-day adjustment (`NONE|NEXT|PREVIOUS`) and a calendar code. The offset
has no direction: AFTER is implied, and the arithmetic function will, if handed a
negative value, simply subtract. Authoring (`ValidateObligationRule`) and the
database (`ck_obligation_offsets`) reject negatives, so a negative offset can only
reach the evaluator from data that bypassed those guards, but nothing in the model
says "BEFORE" in a way a reviewer can read or audit.

Deadlines that run backwards from a date (notice *before* expiry) and deadlines that
depend on conventions the old model leaves implicit (is the anchor day counted, what
happens on 31 January + 1 month or 29 February + 1 year, which time zone, which
cutoff, which calendar version) need those choices recorded in the rule itself,
reviewed with the rule, and frozen with it.

The CTO directive for Q7 requires: an explicit BEFORE/AFTER direction with a
non-negative magnitude; no reinterpretation of existing negative offsets and no
silent change to any current rule's result; AFTER implied only for established
legacy rules; mandatory fields for new-format rules; rejection of negative
magnitudes and missing fields; no universal default offset anywhere; deterministic
evaluation returning the statutory and adjusted dates separately with a calculation
receipt; and NOT_CONFIGURED / NOT_CHECKED, never a guessed date, when a calendar or
time zone is missing or ambiguous.

## Decision

Add **schema version 2** of the deadline definition as an additive extension of
`obligation_rules`. Schema version 1 is the existing format and is untouched.

### Schema v2 fields (`deadline_spec`, JSON, all mandatory except `anchor_label`)

| Field | Values |
|---|---|
| `anchor_kind` | `EXPIRY_DATE`, `ISSUE_DATE`, `EVENT_DATE`, `OTHER_APPROVED_DATE` (needs `anchor_label`) |
| `direction` | `BEFORE`, `AFTER` |
| `magnitude` | integer >= 0 (bounded per unit); absent is an error, there is no default |
| `unit` | `CALENDAR_DAY`, `BUSINESS_DAY`, `MONTH`, `YEAR` |
| `inclusion` | `EXCLUSIVE` (anchor day not counted), `INCLUSIVE` (anchor day counted: boundary one day, or one business day, nearer the anchor; needs magnitude >= 1) |
| `month_end_behaviour` | `CLAMP_TO_LAST_DAY`, `ROLL_TO_FIRST_OF_NEXT_MONTH` (governs MONTH and YEAR, including 29 February) |
| `calendar_id`, `calendar_version` | pins one published calendar version |
| `adjustment_direction` | `NONE`, `NEXT_BUSINESS_DAY`, `PREVIOUS_BUSINESS_DAY` |
| `timezone` | an IANA region zone (`Area/City`) or `UTC`; abbreviations (`EST`), fixed offsets, `Local` and empty are rejected |
| `cutoff_time` | `HH:MM` authority-local; `00:00` is local midnight |

These are engineering conventions that make a rule's meaning explicit. They are
**not** legal content: which values a given authority's deadline takes is for the
rule's author and its legal reviewer, recorded with the rule's sources and
interpretation like any other rule. This ADR and its tests author no jurisdiction
rule, deadline or form; all fixtures are synthetic.

### Storage

`obligation_rules.schema_version SMALLINT NOT NULL DEFAULT 1` and
`obligation_rules.deadline_spec JSONB`. A database CHECK ties them: v1 has no
spec; v2 has a spec with a BEFORE/AFTER direction, a digits-only (hence
non-negative) magnitude, a known unit and every mandatory key, **and** neutral
legacy columns (`offset_months = 0`, `offset_days = 0`, no month-end flag,
adjustment `NONE`, no cutoff flag, no extension). The update guard additionally
freezes `schema_version` and `deadline_spec` even on a draft. A v2 row's legacy
`period_basis`/`anchor` hold the placeholders `EVENT_DRIVEN`/`EVENT_DATE` and
`calendar_code` mirrors `calendar_id`; they carry no meaning for v2 and callers
may not supply them.

### API

- `POST /v1/admin/obligation-rules` accepts `deadline_spec`. With it, the legacy
  `period_basis`, `anchor`, offset, adjustment, cutoff and extension fields must be
  absent (400 `invalid_definition` otherwise). Without it the request is a v1 rule
  exactly as before. Unknown spec fields are rejected.
- `GET` responses add `schema_version` (1 or 2) and, for v2, `deadline_spec`.
- `POST /v1/obligation-rules/{id}/deadline-evaluation` `{anchor_date}` evaluates a
  stored, published v2 rule (new access-control action `obligation_rule` /
  `evaluate_deadline`). Nothing is persisted.

### Evaluation (`domain.EvaluateDeadline`)

A pure function of (rule reference, spec, inputs, calendar version). Order: validate
spec, check calendar identity/version, time zone and cutoff agree, parse the anchor;
shift by direction x magnitude in the unit (business days count only business days
of the pinned calendar); apply inclusion; this is the **statutory date**. Apply the
adjustment direction: the **adjusted date**. Resolve the authority-local cutoff on
the adjusted date to an instant with the existing `ResolveLocalInstant` (a wall time
in a spring-forward gap resolves to the first instant after the gap; one in a
fall-back fold to the earlier occurrence; both stated in the explanation).

Outcomes: `CALCULATED` (200); `NOT_CONFIGURED` (409) for an unpublished rule,
missing/unpublished/other-version calendar, ambiguous or invalid time zone, a time
zone or cutoff that disagrees with the pinned calendar, or a calendar with no
business days; `NOT_CHECKED` (422) for a missing or malformed anchor date. The last
two carry **no** statutory, adjusted or deadline value, in the body or the receipt.

The **calculation receipt** holds the engine version (`deadline-engine/1`), schema
version, rule id and version, the full spec, inputs, calendar id/version/content
digest, status, dates, and a SHA-256 over the canonical JSON of all of that. Same
inputs give the same hash; any change to input, rule version, calendar digest, spec
or engine version changes it. A refusal also carries a receipt.

### Legacy preservation

- `CalculateDueDate`, `ValidateObligationRule`, the pack compiler, the artifact
  format and every v1 column and constraint are unchanged. v1 rules are never
  rewritten or migrated; AFTER is implied for them and is **not stored**.
- A legacy rule that carries a negative offset (only possible from data that
  bypassed the validator/constraint) is evaluated exactly as today. The only
  difference is `DueResult.legacy_negative_offset: true` and one explanation line
  (`omitempty`, so every existing result serialises byte-identically). Its months
  arithmetic is deliberately not "fixed".
- No negative is reinterpreted as BEFORE. Authors who want BEFORE write a v2 rule.

## Consequences

1. New rules are verbose by design; there is no shorthand and no default.
2. The v2 conventions (inclusive counting, month-end roll, adjustment order) are
   choices; the legal reviewer of each rule must confirm they match the source.
3. **A v2 rule cannot yet be compiled into a pack.** The pack artifact format and
   the due-date resolver (`CalculateObligation`) only understand v1. Compilation of
   a pack that contains a v2 rule fails closed (422 `unsupported_deadline_schema`), so a v2
   rule cannot silently become a zero-offset v1 rule. Serving v2 deadlines from
   released packs is a follow-up that needs an artifact-format version bump.
4. Evaluation reads the stored rule and the live published calendar version, not a
   signed pack release, until (3) is done; the receipt records the calendar digest
   so a result can be re-verified.
5. New access-control action and new events are required (see below). Until the
   action is granted, the evaluation endpoint answers 403.
6. Rows are append-only: a v2 rule is superseded by a new version, never edited.

## Migration

`000039_deadline_rule_schema_v2.up.sql` is additive: two columns (`schema_version`
default 1, `deadline_spec` null), two CHECK constraints that every existing row
satisfies, and a replacement `jur_obligation_guard` that adds one immutability
test. Existing rows are not rewritten. Rolling the service back to the previous
binary is safe only while no v2 rule exists: that binary ignores the new columns,
so it would compile a v2 rule named in a pack manifest as a v1 rule with its
placeholder zero offsets. Do not roll the binary back once v2 rules exist; retire
them first (see Rollback).

## Rollback

1. Stop creating v2 rules (revert the service build; v1 behaviour is unchanged).
2. `000039 ... .down.sql` restores the previous guard and drops the constraints and
   columns, but **refuses while any v2 rule exists**, because the table is
   append-only and a v1-only schema cannot represent them. Export the v2 rules
   (`SELECT ... WHERE schema_version = 2`) and restore the database from a
   pre-migration snapshot, or leave the additive columns in place (harmless).

## Events and access control (not implemented here)

Evaluation persists nothing and emits nothing today. If calculations are to be
recorded, `services/eventing` would need: `jurisdiction.deadline_rule.drafted`,
`jurisdiction.deadline_rule.published` (or a `schema_version` field on the existing
`obligation_rule.published` payload), `jurisdiction.deadline.evaluated`,
`jurisdiction.deadline.not_configured`. Access control needs `obligation_rule` /
`evaluate_deadline` (and the existing `obligation_rule` / `create`, `publish`,
`set_provenance` already cover authoring).

## Test plan

Domain (table-driven, `internal/domain/deadline_v2_test.go`): BEFORE and AFTER;
zero magnitude (days, months, business days); INCLUSIVE vs EXCLUSIVE; month-end
clamp and roll in common and leap years; 29 February +/- 1 and +4 years; calendar
days across a leap day; business-day shifts over weekends and a synthetic holiday;
NEXT/PREVIOUS adjustment with statutory and adjusted dates apart; spring-forward and
fall-back cutoffs; local-midnight cutoff in EST and EDT; ambiguous time zones
(abbreviation, `Local`, empty, fixed offset, unknown region, mismatch with the
calendar, cutoff mismatch); missing/wrong-version calendar; unpublished rule;
calendar with no business days; NOT_CHECKED on bad anchors; every mandatory field
and negative magnitude rejected; replay determinism (50 replays, and hash
sensitivity to input, rule version and calendar digest); legacy negative offset
unchanged and flagged, positive legacy unflagged, v1 authoring still rejects
negatives.

Database-backed (`internal/registryit/deadline_v2_integration_test.go`, tag
`integration`): authoring rejection with nothing stored; draft v2 rule; draft not
evaluable; spec and schema-version immutability and neutral-legacy-column
constraints enforced by the database; publish; evaluation with receipt and replay
hash; NOT_CHECKED; pinned-but-absent calendar version gives NOT_CONFIGURED with no
date; v2 rule refused by pack compile; v1 rule keeps `schema_version` 1, no spec,
its offset, is 422 on the v2 endpoint, and negative v1 authoring is still 400.
