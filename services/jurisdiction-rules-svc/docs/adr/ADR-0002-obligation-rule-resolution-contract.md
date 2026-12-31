# ADR-0002: Obligation rule resolution contract (CTO directive Q8)

Status: accepted. Builds on ADR-0001 (schema-v2 deadline rules).

## Decision

obligations-svc certifies licence deadlines from ONE read of this service: `POST /v1/obligation-rules:resolve`
(`RuleResolutionRequest` / `RuleResolution` in `openapi.yaml`).

* Request: `jurisdiction` (code), `obligation_code`, optional `regime` (code), `as_of` (RFC3339, required: the service reads
  no clock). obligations-svc sends the applicability decision's `source_rule_ref` as `obligation_code`, verbatim. That link is
  an assumption of the caller; this service does not derive or normalise it.
* Response: always HTTP 200 with a `status`: `RESOLVED`, `NOT_CONFIGURED` (a rule is in force but does not state a member;
  `missing_fields` names it and the member is absent from `rule`), `NOT_CHECKED` (`NO_RULE`, `UNSUPPORTED_JURISDICTION`,
  `UNSUPPORTED_SCHEMA` for a legacy v1 rule in force, which is returned as identity only) or `AMBIGUOUS`.
* Deterministic and read-only: same stored rules + same `as_of` give the same answer; nothing is persisted, no ledger entry,
  no idempotency key (see `envelope.ReadOnlyPostPaths`). Draft rules are never candidates.
* The rule in force is the PUBLISHED rule whose window contains the UTC date of `as_of` with the latest `effective_from`; a
  tie is `AMBIGUOUS`; a newer legacy rule shadows an older v2 rule.
* Authorization reuses `obligation_calculation` / `calculate` (the action obligations-svc already holds). No new action.

## Provenance (nothing is invented)

| member | source |
|---|---|
| regime | `regulatory_regimes.regime_code` of the rule's regime |
| anchor_precision | `obligation_rules.anchor_precision`, new in migration 000040, stated by the author at drafting; NULL resolves NOT_CONFIGURED |
| source_citation | the cited sources: `authority, title (official_identifier)`; a source without an official identifier makes it missing |
| approver / approved_at | `published_by` / `published_at` (the independent publisher); the interpretation's approver is returned separately |
| calendar_digest | content digest of the PUBLISHED pinned calendar version; missing/draft calendar is NOT_CONFIGURED |
| content_hash | SHA-256 over everything the published rule states (a published rule is immutable) |
| pack | latest RELEASED pack containing the rule, if any (a v2 rule cannot yet be compiled into a pack, so absent today) |

## Consequences

* A v2 rule drafted before migration 000040 has no anchor precision and resolves NOT_CONFIGURED until a new version is drafted.
* The licence deadline engine does not count `BUSINESS_DAY` units, `INCLUSIVE` periods or `ROLL_TO_FIRST_OF_NEXT_MONTH`; it
  refuses such a rule (NOT_CONFIGURED) rather than approximate it.
* The shared fixtures in `testdata/rule-resolution/` are checked against the real response here
  (`internal/registryit/rule_resolution_integration_test.go`) and served by obligations-svc's adapter tests, so the schema
  cannot drift on one side only.
