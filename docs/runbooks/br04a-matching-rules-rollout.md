# Runbook: BR-04a matching rules, rollout and use

**Services:** bank-reconciliation-svc (BNK-05), financial-control-svc
**When:** once, when migration `000025_matching_rules_and_automatic_identity` and the BR-04a build are deployed to an
environment; and whenever a matching rule version or the governed matching tolerance changes.
**Changes data:** the migration adds tables and columns only; nothing existing is rewritten.

## What this adds, and what it does not

BR-04a is the governance and identity layer for automatic matching (ZS-CONTROL-001 invariant 4: rules and tolerances
are versioned and pinned to the run; invariant 5: a tolerance never turns a missing or unauthorized record into a valid
one).

- A **matching rule set** per legal entity, with immutable **versions**: a draft is approved once, by a principal other
  than its author, and is then frozen. The rules carry a SHA-256 that is re-checked every time they are loaded.
- A run is **pinned** to the rule version in effect on the pin date and, when the rules reference a date tolerance, to
  that tolerance as resolved from financial-control-svc, copied with its provenance (policy id and version, metric,
  context, values, basis, effective date, approver, digest). A pin is made once, while the run is still DRAFT, and can
  never change.
- A match made by the engine carries **three identities**: `proposed_by` (the human it ran for), `executed_by` (the
  engine's own service identity) and `decided_by` (the human checker; empty only when the rules confirmed the match
  themselves). Certification is refused to all three.

It does **not** generate candidates, match anything, or apply a tolerance. The matching passes arrive in BR-04b
(exact), BR-04c (date tolerance) and BR-04d (grouping). The existing `POST /v1/reconciliation-runs/{id}/auto-match`
still takes caller-supplied candidates and records them as the calling principal's own (direct)
matches, on an unpinned run. On a run pinned to matching rules it answers 409 `run_pinned_to_matching_rules`: the pinned
workflow is the only way to match such a run automatically. A pinned tolerance on a run is a record of what would govern a future pass, not matching by tolerance.

## 1. Configure

bank-reconciliation-svc:

| Variable | Meaning | Default |
|---|---|---|
| `FINANCIAL_CONTROL_SERVICE_URL` | financial-control-svc, the single authority for the tolerance | `http://financial-control-svc:8171` |
| `MATCHING_ENGINE_PRINCIPAL_ID` | the engine's service identity (`executed_by`). Never request input. Cannot certify, cannot confirm an automatic proposal | `service:bank-reconciliation-svc:matching-engine` |

Give the engine identity a name no human principal can hold. Changing it later is allowed: the old value stays on
the matches it made, and certification refuses both.

## 2. Authorization

Two new actions, checked against the rule set's or the run's legal entity. They must be seeded in
authorization-svc and granted before the routes are usable (until then they answer 403):

- `BANKREC_MATCHING_RULES_MANAGE`: publish a rule set or a new version.
- `BANKREC_MATCHING_RULES_APPROVE`: approve a version. Grant this to a different person than MANAGE. The store and
  the database also refuse approval by the author, so holding both grants does not let one person approve their own
  rules.

Pinning a run uses the existing `BANKREC_RUN`; reading uses `BANKREC_READ`. Resolving the tolerance calls
financial-control-svc as the pinning principal, who therefore needs `FINCTRL_READ` on the entity.

## 3. Prepare the governed tolerance (only for rule sets that use one)

A rule set with a date-tolerance pass references a financial-control tolerance policy by metric and context; it holds
no value. Before such a rule set can be pinned, financial-control-svc must hold, for the entity and metric, an
**approved** policy whose `effective_from` has arrived and whose `permitted_contexts` lists
`BANK_RECONCILIATION_MATCHING` (an empty list permits nothing, and policies created before XC-10 have none: publish
and approve a new version that lists it). Its date basis must be `CALENDAR`; `BUSINESS` is refused because no
business-day calendar exists. A rule set with only exact passes needs none of this.

Check what would be resolved:

```
GET {financial-control}/controls/v1/tolerance-policies/resolve?legal_entity_id=…&metric=…&context=BANK_RECONCILIATION_MATCHING
```

`404 tolerance_not_configured` and `422 context_not_permitted` here mean the pin will be refused the same way.

## 4. Publish, approve, pin

```
POST /v1/matching-rule-sets                       {legal_entity_id, name, rules, effective_from?, reason}   → 201, version 1 (DRAFT)
POST /v1/matching-rule-sets/{id}/versions         {based_on_version, rules, effective_from?, reason}        → 201 (DRAFT)
POST /v1/matching-rule-sets/{id}/versions/{n}/approve                                                       → 200 (by someone else)
GET  /v1/matching-rule-sets/{id}                                                                            → set + every version
POST /v1/reconciliation-runs/{run}/bind-matching-rules   {rule_set_id}                                      → 201 pinned / 200 already pinned
GET  /v1/reconciliation-runs/{run}/matching-pin                                                             → the sealed pin
```

- The version in effect is the latest **approved** one whose `effective_from` has arrived. A version cannot be approved
  with an effective date earlier than one already approved (409/422 `effective_from_backdated`).
- A new version must name the latest version its author read (`based_on_version`); if someone published since, it is
  refused (409 `version_conflict`) so nobody overwrites a change they have not seen.
- Pin **before freezing**. A run that is already frozen, certified or superseded cannot be pinned
  (409 `run_not_pinnable`). A run holds one pin; asking again for the same rule set returns it unchanged (200), asking
  for another is 409 `run_already_pinned`. The pin is resolved for **today** (the pin date), not the statement date.
- A **reperformed** run is a new run: it starts with no pin and gets its own, resolved afresh.

## Refusals and what they mean

| Response | Meaning | Action |
|---|---|---|
| 503 `tolerance_unavailable` | financial-control-svc could not be reached; no pin was made | retry when it is back |
| 502 `tolerance_integrity` | the tolerance answer failed its checks (digest, wrong entity/metric/context/date) | do not retry blindly; raise with the financial-control owner |
| 422 `tolerance_context_not_permitted` / `tolerance_not_configured` / `tolerance_basis_unsupported` | the policy is missing, not permitted for matching, or business-day based | fix the policy (section 3) |
| 422 `no_effective_rules` | the set has no approved version in effect today | approve one, or wait for its effective date |
| 409 `rules_changed_retry` | the version in effect changed while pinning | retry |
| 500 `matching_rules_integrity` | a stored rule document no longer matches its sealed digest | stop; this is tampering or corruption, escalate |
| 403 `entity_scope_mismatch` | the rule set belongs to another legal entity than the run | use the entity's own rule set |

## Rollback

The down migration refuses while any rule set, version, pin or automatic match exists, because they are evidence of
what governed a run. Before any such row exists, `000025` can be rolled back normally. After, correct forward: publish
a new version.

## Not yet in place

- No candidate generation or matching pass (BR-04b onward). Pinning is possible and enforced; nothing consumes the pin.
- Runs started before this release have no pin, and need none until an engine matching pass is run on them.
- The two new authorization actions must be seeded by the authorization-svc owner.
