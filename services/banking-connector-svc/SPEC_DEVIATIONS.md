# Spec deviations — banking-connector-svc (BNK-02, BNK-03, BNK-04)

Governing document: `ZoikoSuite_Banking_Cash_Treasury_Detailed_Service_Specifications_v1_0.docx`
(ZS-SVC-E-001 v1.0), §7 tables 14–17 (BNK-02), 18–21 (BNK-03) and 22–25
(BNK-04); §2 invariants 2, 3, 4, 5, 6, 7 and 8; §4 shared context,
idempotency, errors, external-state, sensitive-data and evidence contract; §5
entities `BankConnection`, `BankConnectionCredentialRef`, `BankStatement`,
`BankStatementSource`, `CanonicalBankTransaction` and
`BankNormalizationVersion`; §6 events; and the §12 negative paths named in
tables 17, 21 and 25. The copy in `docs/architecture/original_doc/` is
byte-identical to the one in `docs/architecture/`.
First survey of this service against the spec (2026-10-22).

**Citation check.** Every BNK-02/03/04 line cited in the review request was
compared against the docx text. The purpose, authoritative ownership,
required/server-resolved inputs, commands, queries, state model, permissions,
segregation-of-duties rule, events, dependencies, failure/degradation
semantics, evidence and the minimum negative-path certification for all three
profiles match the text in tables 14–25. Where the register below says “spec
says”, it is quoting those tables, not an inference from the service.

## Overall

The service has three capabilities layered onto one existing PostgreSQL
service:

- **BNK-02** has a real consent/lifecycle state machine, a token-reference
  field that is never serialized, a vault revoke for revoke and rotation, a
  region-policy table, and all nine explicit commands at some level.
- **BNK-03** has immutable statement lines, a terminal-state trigger, a
  duplicate key, balance validation, quarantine and a narrow reprocess reset.
  It does **not** have the raw source payload/reference, a real import
  watermark, statement-period or parser/schema evidence, or a declared
  completeness population.
- **BNK-04** has immutable canonical versions, `superseded_by` lineage,
  unknown-code routing to a mapping exception, a maker-checker approval,
  raw date/amount/currency now derived from the immutable statement line,
  and (2026-10-30) raw-lineage, normalization-version and list/exception
  queries. It does **not** have a real mapping/schema version snapshot (the
  queries honestly expose that gap rather than papering over it — see A19)
  or the spec's canonical quarantined state.

The largest open risks are **A10/A11** (raw source and watermark absent),
**A19/A21** (mapping version and normalization authority), **A1** (read
authorization), and the cross-service BNK-05 watermark mismatch in section C
(C1). The BNK-05 principal mismatch (C2) was closed on 2026-10-24. None of those is a small local patch; they need a source-evidence
table, a versioned mapping registry, and a cross-service auth decision.

Rough coverage after this pass: **BNK-02 ~65%, BNK-03 ~40%, BNK-04 ~60%**
(BNK-04 revised 2026-10-30: all four table-23 queries now exist, see A20).
The percentages are a judgment, not a test count.

Status key: **Done** = implemented as named; **Partial** = route exists but a
listed gap remains; **Missing** = no route or no callable path.

## Command and query coverage

### BNK-02 — Bank Connection

| Spec command / query | Route or callable | Status |
|---|---|---|
| CreateConnectionRequest | `POST /v1/banking/connections/request` (`InitiateConnection`) | Done; account/entity/currency binding added this pass. Retry with the same `correlation_id` does not compare the new payload to the original (A9). |
| CompleteConnectionAuthorization | `POST /v1/banking/connections/{id}/complete-authorization` | Partial; scope-subset and future-expiry guards added. Token lease is not verified against the vault, and no authorization-transaction/provider-response evidence is stored (A5). |
| ActivateConnection | `POST /v1/banking/connections/{id}/activate` | Done; expiry and region guards added at the handler. The store still permits a direct caller to activate without an expiry check (A6). |
| RefreshConnection | `POST /v1/banking/connections/{id}/refresh` | Partial; future-expiry guard added. The old lease is overwritten without a vault revoke (A6). |
| ReconsentConnection | `POST /v1/banking/connections/{id}/reconsent` (`TriggerReconsent`) | Partial; the state transition exists, but there is no new requested-scope input and no independent approval (A4). |
| SuspendConnection | `POST /v1/banking/connections/{id}/suspend` | Done; suspension is now reversible and no longer revokes the vault lease (B2). Health is not changed (A7). |
| RevokeConnection | `POST /v1/banking/connections/{id}/revoke` | Partial; vault revoke precedes the DB write, but there is no retry/outbox and an empty lease is a no-op (A6). |
| ReconnectProvider | `POST /v1/banking/connections/{id}/reconnect` | Done; expired credentials are rejected for DEGRADED/SUSPENDED (A6). RECONSENT_REQUIRED re-enters AUTHORIZING. |
| RotateConnectionCredential | `POST /v1/banking/connections/{id}/rotate-credential` | Partial; old lease is revoked before the DB update, with no cross-system atomicity (A5/A6). |
| GetConnection | `GET /v1/banking/connections/{id}` and `/accounts/{id}` | Done; full projection added. No read authorization (A1). |
| GetConnectionHealth | Missing | — (A2). |
| GetConnectionScopes | Missing | —; `consent_scope` is embedded in GetConnection (A2). |
| GetConsentHistory | `GET /v1/banking/connections/{id}/events` | Partial; requires MANAGE, not read/support, and stores only type/detail/actor, not scopes or provider evidence (A2/A5). |
| ListConnections | `GET /v1/banking/connections` and `/accounts` | Done; full projection added. No read authorization (A1). |
| GetAvailableActions | Missing | — (A2). |

### BNK-03 — Statement Ingestion

| Spec command / query | Route or callable | Status |
|---|---|---|
| IngestStatement | `POST /v1/banking/statements/ingest` | Partial; immutable lines and stable `(connection_id, content_hash)` replay exist. No raw payload/reference; hash is caller-supplied; no watermark/period/parser evidence (A10/A11). |
| ValidateStatement | `POST /v1/banking/statements/{id}/validate` | Partial; balance-only. Does not compare account, currency, period, declared count or control totals (A12). |
| ReprocessQuarantinedStatement | `POST /v1/banking/statements/{id}/reprocess` | Partial; migration 008 allows only `QUARANTINED → RECEIVED` with an empty reason. It does not create a new parser/mapping version or new evidence (A15/B4). |
| SupersedeStatementMapping | Missing | — (A14). |
| CloseStatementImport | Missing | — (A14). |
| QuarantineStatement | `POST /v1/banking/statements/{id}/quarantine` | Partial; status/reason only, no authz or event (A15/A17). |
| GetStatement | Missing | —; `ListStatements` is the nearest read (A14). |
| GetStatementRawReference | Missing | —; no raw payload/reference exists (A10). |
| ListStatements | `GET /v1/banking/connections/{id}/statements` | Done after this pass for status/hash/source/batch/quarantine fields. No read authz (A17). |
| GetImportWatermark | Missing | — (A11/A14). |
| GetIngestionEvidence | Missing | — (A11/A14). |
| ListQuarantinedStatements | Missing | — (A14). |
| (legacy) | `POST /v1/banking/statements` | Not a spec command; creates a header-only `ACCEPTED` row with no lines, hash, watermark or raw source, and ignores `raw_content` (A18). |

### BNK-04 — Transaction Normalization

| Spec command / query | Route or callable | Status |
|---|---|---|
| NormalizeTransaction | `POST /v1/banking/transactions/normalize` | Partial; mapping lookup and raw-line values are real. No statement-acceptance gate and no legal-entity authz (A21/A23). |
| ReNormalizeTransaction | `POST /v1/banking/transactions/{id}/re-normalize` | Partial; supersedes the prior row and preserves it, but the category is arbitrary caller input and the “mapping version” is only a per-line counter (A19/A21). |
| QuarantineTransaction | `POST /v1/banking/transactions/quarantine` | Partial; creates an OPEN mapping exception. It can be called after a canonical row exists and does not create a canonical `QUARANTINED` version (A22/A23). |
| SupersedeNormalization | Missing as a named command | —; `re-normalize` performs a supersession, but there is no mapping-correction/re-performance command (A22). |
| ApproveMappingException | `POST /v1/banking/mapping-exceptions/{id}/approve` | Partial; maker-checker is real. Category/counterparty are arbitrary caller input and the new row gets `mapping_version = 1`, not a mapping-registry version (A19/A21). |
| GetBankTransaction | `GET /v1/banking/canonical-transactions/{id}` | Done, but no read authz beyond the principal check (A21), and the amount is a JSON float. BNK-05's client now sends the principal (C2, closed). |
| GetRawLineage | `GET /v1/banking/canonical-transactions/{id}/raw-lineage` | Done (2026-10-30): traces one canonical transaction back through its statement line and statement to the connection it arrived on; `bank.transaction.read` authz on the resolved legal entity (A20). |
| GetNormalizationVersion | `GET /v1/banking/canonical-transactions/{id}/normalization-version` | Done (2026-10-30): returns `mapping_version` with a fixed `caveat` string carrying A19's limitation into the response itself (A20). |
| ListTransactions | `GET /v1/banking/canonical-transactions` | Done (2026-10-27): NORMALIZED rows of one legal entity, with bank-account, currency and date filters, an exact decimal amount, keyset pagination and `bank.transaction.read` authz (A20). |
| ListNormalizationExceptions | `GET /v1/banking/mapping-exceptions` | Done (2026-10-30): keyset-paginated, optional `status` filter; platform-scoped `mapping.exception.approve` authz, same posture as `ApproveMappingException` (A20). |

## State, events and permissions

| Area | Implemented | Spec requirement / gap |
|---|---|---|
| BNK-02 state | `REQUESTED`, `AUTHORIZING`, `ACTIVE`, `SUSPENDED`, `RECONSENT_REQUIRED`, `REVOKED`; legacy `CONNECTED`/`DISCONNECTED`; health status separate. | Table 16: `Requested → Authorizing → Active → Degraded/Suspended → ReconsentRequired → Revoked`; token/credential versions separate. `DEGRADED` status is defined but no command sets it, and health can remain `HEALTHY` while `SUSPENDED` (A7). |
| BNK-03 state | `RECEIVED → VALIDATING → ACCEPTED/QUARANTINED`; `REJECTED` defined but never produced; migration 008 allows `QUARANTINED → RECEIVED`. | Table 20: Received → Validating → Accepted/Quarantined/Rejected; accepted raw evidence immutable; mapping/parser correction produces a superseding processed version. No superseding processed version and no rejected path (A15). |
| BNK-04 state | Canonical `NORMALIZED`/`SUPERSEDED`; quarantine is a separate `mapping_exceptions` row. | Table 24: RawCaptured → Normalized/Quarantined; canonical versions immutable; mapping correction creates a superseding version. No canonical `QUARANTINED` state, no mapping-correction command (A22). |
| BNK-02 events | Outbox: `bank-connection.requested`; legacy `bank-connection.created`. Internal `bank_connection_events` for the rest. | Table 16: Requested, Activated, Degraded, ReconsentRequired, Revoked, CredentialRotated. Five of six spec events never reach the outbox; Degraded is never emitted because no status path sets it (A3). |
| BNK-03 events | Outbox: `bank-statement.ingested`. | Table 20: Received, Accepted, Quarantined, Rejected, Superseded. Only one of five is emitted; none for quarantine/reprocess (A16). |
| BNK-04 events | Outbox: `banking.transaction.normalized`, `banking.transaction.renormalized`, `banking.mapping_exception.raised`, `banking.mapping_exception.approved`. | Table 24: Normalized, Quarantined, NormalizationSuperseded. Normalized exists; the other two spec facts are represented by implementation-specific events or not emitted (A22). |
| BNK-02 permissions | `BANKING_CONNECTION_CREATE`, `_MANAGE`, `_REVOKE`. | Table 16: `bank.connection.read/manage`, `authorize`, `revoke`, `support`. No read, authorize or support action; none of the strings is registered in the access-control taxonomy (A1/A4). |
| BNK-03 permissions | `BANKING_STATEMENT_INGEST` is checked. `BANKING_STATEMENT_VALIDATE` is defined but never checked. | Table 20: `statement.read`, `statement.ingest`, `statement.quarantine.manage`, `statement.raw.read`. Validate/accept/quarantine/reprocess check only a principal; ListStatements checks nothing (A17). |
| BNK-04 permissions | `BANKING_MAPPING_EXCEPTION_APPROVE` and `BANKING_MAPPING_MANAGE` are checked platform-wide. `BANKING_TRANSACTION_NORMALIZE` is defined but never checked. | Table 24: `bank.transaction.read`, `bank.transaction.normalize`, `mapping.exception.approve`. Normalize/re-normalize/quarantine check only a principal; read checks only principal; none registered in taxonomy (A21). |

## A. Deviations and gaps not fixed in this pass

### BNK-02 — Bank Connection

- **A1. Read authorization is absent on BNK-02 reads.** `GetConnection` and
  `ListConnections` are tenant-scoped only; they never call
  `CheckAllowed`, and `BankConnection.TokenLeaseRef` is `json:"-"`, so no raw
  token is exposed, but account ids, provider refs, scopes, health, region
  and expiry are visible to any principal that can reach the service.
  `GetConsentHistory` requires `BANKING_CONNECTION_MANAGE` rather than a
  read/support action, so support cannot read it and an ordinary reader
  cannot use the query at all. Table 16 names `bank.connection.read/manage`,
  `bank.connection.authorize`, `bank.connection.revoke` and
  `bank.connection.support`; only manage/revoke/create exist, none is
  registered in the access-control taxonomy, and there is no read or support
  distinction. This is the same gap BNK-05 A10 records for reconciliation
  reads.
- **A2. Three BNK-02 queries are missing and the fourth is thin.**
  `GetConnectionHealth`, `GetConnectionScopes` and `GetAvailableActions` have
  no route (table 15). Health and scopes are embedded in `GetConnection`,
  which is not the same contract: there is no freshness/health transition
  view and no action map for a caller that must decide whether to activate,
  reconnect or revoke. `GetConsentHistory` exists as
  `/connections/{id}/events`, but it returns only
  `event_id/connection_id/tenant_id/event_type/detail/actor/created_at`;
  detail is empty for most transitions and there is no scope grant, consent
  version, authorization transaction or provider response (A5).
- **A3. BNK-02 events are mostly internal audit rows, not outbox facts.**
  `InitiateConnection` emits `bank-connection.requested`; the legacy
  `CreateConnection` emits `bank-connection.created`. Complete, activate,
  refresh, reconsent, suspend, revoke, reconnect and rotate only insert into
  `bank_connection_events`, which is append-only but is not the §6 outbox and
  is not published to consumers. Table 16 requires six events
  (`BankConnectionRequested`, `Activated`, `Degraded`, `ReconsentRequired`,
  `Revoked`, `CredentialRotated`). Five are absent from the outbox, and
  `BankConnectionDegraded` has no state transition that would produce it.
  A consumer such as BNK-08 cannot learn that consent was revoked or a
  credential rotated except by polling.
- **A4. Scope expansion has a subset check but no independent approval.**
  The handler now rejects a granted scope outside the connection's recorded
  scope set (`domain.ScopeSubset`), which closes the “Scope expands without
  reauthorization” negative path at the first authorization. But the spec's
  SoD line also says “Connection administrator cannot self-approve elevated
  scope expansion where policy requires” (table 16). There is no elevated
  scope/approval policy, no second principal, and no
  `bank.connection.authorize` action. A principal who can initiate can also
  complete the authorization; the check proves the grant is a subset of what
  was requested, not that a second human approved a sensitive scope.
  `consent_scope` is also overwritten with the granted set, so a scope
  requested at initiation but not granted is lost; the second reconsent cycle
  is therefore conservative (B3). Persisting `requested_scope` separately
  and adding an approval step are the next design decisions.
- **A5. Credential references have no version chain or authorization
  evidence.** The spec's authoritative ownership includes “token/secret
  reference; authorization method; consent expiry; connection health;
  reconnect/revocation history” (table 15) and §5 names a separate
  `BankConnectionCredentialRef`. This service stores a single mutable
  `token_lease_ref` and `token_expires_at` on `bank_connections`; Complete,
  Refresh and Rotate overwrite them. There is no credential-version row, no
  authorization transaction id, no provider response, no certificate/key
  reference, and no proof that a caller-supplied lease belongs to this tenant
  or connection. The vault client can revoke a lease by id, but it cannot
  validate a new one. This fails invariant 3/4 (“tokens/credentials ...
  referenced from business records”; “consent/scopes/expiry/revocation are
  versioned and enforceable”) and table 17's evidence line. It also makes
  “revocation must propagate and be verifiable” weaker than the spec.
- **A6. Credential lifecycle has non-atomic and unverified edges.**
  `RefreshConnection` replaces `token_lease_ref` without revoking the old
  lease; the old lease can remain live until expiry and is no longer
  reachable by the service. `RotateConnectionCredential` revokes the old
  lease in the vault and then writes the DB; if the DB write fails, the
  connection points at a revoked lease. `RevokeConnection` does the vault
  call before the DB write and returns 503 on vault failure with no durable
  retry/outbox; that is fail-closed for the API but not a verifiable
  propagation record. The store-level `ActivateConnection` only requires a
  non-empty lease, not a future expiry; the handler now checks expiry, but a
  direct/in-process caller can bypass it. These are table 16/17
  failure-and-evidence gaps, not small route fixes.
- **A7. Region enforcement is opt-in, provider approval is not modeled, and
  `DEGRADED` is unreachable.** `bank_region_policies` allows a region per
  legal entity, but a legal entity with zero rows is unrestricted; the
  service logs a warning and proceeds. Table 16 says “provider-region
  conflict blocks activation” and table 15 lists provider approval and
  region/residency as server-resolved context. There is no provider approval
  record and no default/deny-by-absence region policy. The status constant
  `DEGRADED` exists, but no command transitions to it; `TriggerReconsent`
  goes straight to `RECONSENT_REQUIRED` and sets health `DEGRADED`.
  `SuspendConnection` changes status but leaves health unchanged. The state
  model therefore has states the UI can name but the service cannot enter,
  and a suspended connection can still report `HEALTHY`.
- **A8. Legacy connection routes bypass the BNK-02 lifecycle.** `POST
  /v1/banking/connections` (and the `/accounts` alias) still creates a
  `CONNECTED` row with only the original nine columns: no `bank_account_id`,
  no BNK-01 verification, no requested/consent scope, no token reference,
  no expiry, no region policy, no correlation id. It is authorized with
  `BANKING_CONNECTION_CREATE`, but it does not satisfy table 15's required
  inputs or table 16's state model. Treasury-svc's `ListConnectionOptions`
  filters on `bank_account_id`, so these legacy rows are invisible to BNK-01
  even after the projection fix. This is a public compatibility route, so it
  was documented rather than removed; the safe next step is to delegate it
  to `InitiateConnection` or return a deprecation error.
- **A9. Idempotent initiate replay does not bind the request payload.**
  `InitiateConnection` deduplicates on `(tenant_id, correlation_id)` and
  returns the original row, but it does not compare bank account, legal
  entity, bank name, provider ref or requested scopes. A retry with a
  different payload silently returns the old connection; a retry after the
  account is no longer verifiable fails before reaching the idempotency
  lookup. The shared idempotency contract (table 7) says duplicate calls
  return the original stable result; it does not authorize a changed request to be
  treated as the original. A stored request fingerprint or a 409 on
  mismatch is needed.

### BNK-03 — Statement Ingestion

- **A10. No raw source/reference is stored; `content_hash` is caller-supplied.**
  BNK-03's authoritative ownership is `BankStatement; raw source
  reference/hash; provider/file source ID; statement period; opening/closing
  balances; transaction population; import watermark;
  ingestion/rejection/quarantine evidence` (table 19). The schema has a
  statement header and immutable lines, but no `BankStatementSource`, no raw
  payload, no raw file reference, no declared period, and no computed hash.
  `content_hash` is whatever the caller sends; it is not SHA-256 of the
  bytes, and the legacy `IngestStatementRequest.RawContent` field is accepted
  and discarded. This fails invariant 5 (“Accepted bank statements/raw
  provider evidence are immutable or verifiably referenced by cryptographic
  hash”) and the §5 `BankStatementSource` entity. The negative-path
  certification “Duplicate statement imported twice” and “Statement for
  wrong account accepted” cannot be proven from stored evidence alone
  (A11/A12).
  **Partially closed 2026-11-20:** `IngestStatement` now accepts an optional
  raw file (`raw_file_content_base64`/`raw_file_content_type`/
  `raw_file_name`), stores it in document-vault-svc (the platform's real
  evidence/file store — `internal/documentvault`) and persists the returned
  `document_id` plus document-vault-svc's own computed SHA-256
  (`raw_file_document_id`/`raw_file_checksum_sha256`, migration 012). A
  disputed statement can now have its original bytes pulled back up and
  independently re-hashed, not just compared against a caller-supplied
  digest. Still open: `content_hash` itself remains caller-supplied rather
  than server-computed, the raw file is optional (a caller can still omit
  it), and `GetStatementRawReference`/`GetImportWatermark`/
  `GetIngestionEvidence` are still not separate queries — the reference is
  only visible today via `ListStatements`/the ingest response. No
  `BankStatementSource` entity, declared period or parser/schema version was
  added.
- **A11. No import watermark, period, parser/schema version or ingestion
  evidence query.** `GetImportWatermark`, `GetStatement`,
  `GetStatementRawReference`, `GetIngestionEvidence` and
  `ListQuarantinedStatements` are absent (table 19). There is no
  `import_watermark` column, no statement-period start/end, no parser/schema
  version, no file security-scan result, and no control-total/row-count
  evidence beyond `transaction_count = len(lines)`. Invariant 6 (“Statement
  ingestion is idempotent and maintains a source/import watermark and
  completeness controls”) is not met. BNK-05's A12/B7 note that its
  `source_watermark` is a local placeholder and that BNK-03 should own the
  real watermark is correct: this service does not own one yet.
- **A12. Completeness is not checked, only the balance equation.**
  `ValidateStatement` reads `opening_balance`, `closing_balance` and
  `SUM(lines.amount)`, and quarantines on a mismatch. It does not compare a
  declared transaction count, account, currency, statement period or control
  totals; the API does not accept a declared population separate from the
  lines it receives. A truncated file that happens to balance is accepted as
  complete. `IngestStatement` also accepts an empty format, zero statement
  date, zero line dates, zero/negative amounts, empty currencies and mixed
  currencies; `transaction_count` is simply the number of supplied lines.
  Table 18 requires “reproducible account/period/balance/transaction
  completeness”; table 20 says “partial import cannot masquerade as
  complete”; table 21 lists “Partial file marked complete”. None of those is
  enforced. The store's `connection_id` foreign key and the HTTP
  `GetConnectionByID` check stop a random connection id, but there is no
  check that the connection's BNK-01 account is still active or that line
  currencies match the account.
- **A13. Duplicate/replay semantics depend on a caller-controlled hash.**
  The unique index is `(connection_id, content_hash) WHERE content_hash <> ''`.
  A re-upload with the same hash returns the original rows; a re-upload of
  the same bytes with a different hash creates a second statement; a
  re-upload with the same hash but different lines returns the original
  lines without a conflict. An empty hash bypasses dedupe entirely. The
  legacy `POST /v1/banking/statements` inserts `content_hash = ''` and status
  `ACCEPTED` with no lines, so it is a duplicate/completeness bypass as well
  as a lifecycle bypass (A18). Table 20 says “Duplicate/replayed source is
  idempotently rejected/replayed to stable result”; table 21's negative path
  is “Duplicate statement imported twice”. Stable *by caller hash* is not
  the same as duplicate detection over source bytes.
- **A14. BNK-03 commands and queries are missing.**
  `SupersedeStatementMapping` and `CloseStatementImport` have no route;
  `GetStatement`, `GetStatementRawReference`, `GetImportWatermark`,
  `GetIngestionEvidence` and `ListQuarantinedStatements` have no route
  (table 19). `ListStatements` is a connection-scoped legacy route, not a
  statement-by-id read, and it returns no raw reference. This is a
  query/command coverage gap, not a naming difference.
- **A15. The `REJECTED` state is never produced and reprocess is a loop.**
  `StatementRejected` and the state model exist, but no command or handler
  sets `REJECTED`. `ReprocessQuarantinedStatement` resets the same immutable
  lines to `RECEIVED`; it cannot add a corrected line population, change a
  parser version, or supersede a prior processed statement. A balance
  mismatch caused by the original lines will simply quarantine again. Table
  20 requires “mapping/parser correction produces superseding processed
  version”; the service has no such version. The reprocess reset also emits
  no event and records no actor/reason/evidence (table 21).
- **A16. BNK-03 events are one of five.** Only `bank-statement.ingested`
  reaches the outbox. `BankStatementReceived`, `BankStatementAccepted`,
  `BankStatementQuarantined`, `BankStatementRejected` and
  `BankStatementSuperseded` are absent (table 20). Quarantine and reprocess
  produce no outbox event at all, so a consumer cannot observe the state that
  matters for close/reconciliation.
- **A17. Statement control actions have no legal-entity authorization.**
  Validate, accept, quarantine and reprocess call `requirePrincipal` only;
  they do not resolve the statement's connection/legal entity or check
  `BANKING_STATEMENT_VALIDATE`. The constant is defined but never used.
  `ListStatements` also has no read authorization and returns the raw-source
  hash, source/import-batch ids and creator principal to any tenant
  principal. Table 20 names `statement.read`, `statement.ingest`,
  `statement.quarantine.manage` and `statement.raw.read`; only ingest is
  checked. This is the same pattern as BNK-05's A10/A12 and is a real
  control gap, not a deployment preference.
- **A18. The legacy statement route is a lifecycle bypass.** `POST
  /v1/banking/statements` requires ingest authz and a verifiable connection,
  then calls `RecordStatement`, which inserts status `ACCEPTED` with
  `transaction_count` from the caller, no lines, no hash, no source id, no
  batch id and no raw content. `raw_content` in the request is ignored. A
  caller can therefore create an accepted, immutable header with zero
  evidence. This violates table 19's inputs and table 20's accepted-evidence
  rule. Like the legacy connection route, removing or delegating it is a
  deployment/contract decision; it is not fixed here.

### BNK-04 — Transaction Normalization

- **A19. Mapping version is not a mapping/schema version.** Table 23 makes
  “mapping version; supersession chain” authoritative; table 24 says
  “mapping correction creates superseding version”; table 25 requires
  “canonical version, mapping/version, timezone/sign decisions”. The
  service's `mapping_version` is an integer incremented on each
  re-normalization of a line (default 1), not an identifier/version of the
  mapping dictionary entry or parser/schema. `bank_transaction_mappings` has
  no version column, no update path, no immutability trigger and no
  `BankNormalizationVersion` table. `ApproveMappingException` inserts
  `mapping_version = 1`; `ReNormalizeTransaction` inserts `prior + 1` with a
  caller-supplied category. A later reader cannot reproduce which mapping
  produced a canonical row. This fails invariant 7 and the negative path
  “Mapping version not retained”.
- **A20. Raw-lineage, normalization-version and list queries were missing**
  (closed 2026-10-30: all four table-23 queries now have routes;
  `ListTransactions` closed first, 2026-10-27). Previously only
  `GetBankTransaction` existed; `GetRawLineage`, `GetNormalizationVersion`,
  `ListTransactions` and `ListNormalizationExceptions` had no route (table
  23). The remaining weakness this closure does not touch is A19: there is
  still no real mapping/schema version, only a per-line counter —
  `GetNormalizationVersion` exposes that honestly (a `caveat` field) rather
  than closing it.

  *ListTransactions (2026-10-27).* Route:

      GET /v1/banking/canonical-transactions?legal_entity_id=…
          [&bank_account_id=…][&currency=…]
          [&transaction_date_from=YYYY-MM-DD][&transaction_date_to=YYYY-MM-DD]
          [&limit=…][&cursor=…]

  It is mounted next to `GetBankTransaction` in
  `internal/handler/bnk0304_handler.go` (`ListCanonicalTransactions`), and
  the store is `PgStore.ListCanonicalTransactions` in
  `internal/store/bnk0304_store.go`. It exists for
  reconciliation-intelligence-svc's A2b: proposing a bank-side counterpart
  as well as a ledger one.
  - *bank_account_id join.* It exists only on `bank_connections`, so a
    transaction reaches it through its line and statement:

        FROM bank_transactions_canonical t
        JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
        JOIN bank_statements s      ON s.statement_id = l.statement_id
        JOIN bank_connections c     ON c.connection_id = s.connection_id
        WHERE t.status = 'NORMALIZED' AND c.legal_entity_id = $1
          AND ($2 = '' OR c.bank_account_id = $2) AND ($3 = '' OR t.currency = $3)
          AND (from/to bounds on t.transaction_date, half-open in UTC)
          AND ($6 = '' OR t.transaction_id COLLATE "C" > $6)
        ORDER BY t.transaction_id COLLATE "C" LIMIT limit + 1

    Every row carries `bank_account_id` and `connection_id`.
    `bank_account_id` is null for a pre-BNK-02 connection (stored as `''`),
    and such a row never matches a `bank_account_id` filter.
  - *Tenant isolation.* There is no tenant predicate in the query. All four
    tables are FORCE ROW LEVEL SECURITY on `app.tenant_id`, which
    `withTenant` sets from the verified request, so the read cannot diverge
    from the policy. The control-population read differs: it adds explicit
    tenant predicates as well.
  - *Status.* NORMALIZED only. QUARANTINED and SUPERSEDED rows are never
    returned, and there is no parameter to ask for them; stale versions
    belong to `GetNormalizationVersion`/`GetRawLineage`.
  - *Amount.* An exact decimal string, never a float64: `t.amount::text` is
    scanned into a string. NUMERIC(18,4) renders with exactly four places,
    so `125.5` is `"125.5000"`.
  - *Response type.* `domain.CanonicalTransactionListItem` is a dedicated
    type, so `GetBankTransaction`'s float `amount` is not inherited.
    `GetBankTransaction` itself is unchanged and still serializes a float.
  - *Pagination.* It follows the control-population route: `limit` defaults
    to 1000 and is clamped at 5000, with an opaque base64 `cursor` and a
    limit+1 fetch. `next_cursor` is present exactly when more rows exist, so
    a full page is never indistinguishable from the last one. Unknown or
    repeated query parameters are 400.
  - *Authorization.* A real authorization-svc decision on the legal entity
    for `bank.transaction.read`, the spec's own table-24 name. The route
    does not repeat A21's principal-only check.
    - The action is registered (TAXONOMY naming) by access-control-svc
      migration 000022.
    - Its down migration refuses while any bundle grants the action, and
      sets `row_security = off` first because `permission_bundle_defs` is
      FORCE RLS.
    - *Observed, partially fixed:* `000020_register_payment_status_actions`'s
      down (this domain's own migration) was missing the same line; fixed
      here and reverified by hand under a NOBYPASSRLS owner (refuses while a
      different tenant's bundle still grants one of its actions; succeeds
      once cleared). `000020_register_auth_plane_actions` and `000021`
      (Identity/Governance) have the identical gap and were left untouched —
      flagged to that domain's owner rather than edited here. Two migrations
      also share the number 000020; the glob-and-sort migration runner
      applies both deterministically (alphabetical by full filename), so
      this is a numbering-hygiene problem, not a runtime ambiguity.
  - *Index.* Migration 009 adds `idx_bank_txn_canonical_tenant_status_date`
    `(tenant_id, status, transaction_date)`. It is index only, so its down
    has no guard.
  - *Tests:* `internal/store/list_transactions_contract_test.go`, run
    through the real router and Postgres as a NOBYPASSRLS role:
    - the date window is inclusive at both UTC day ends;
    - currency and bank-account filters across several connections, with a
      null account;
    - QUARANTINED and SUPERSEDED excluded, and the superseding correction
      included;
    - cross-tenant isolation, even with identical entity and account ids;
    - the exact amount `98765432109876.5432` comes back as that string.
      Through float8 it would be `98765432109876.55`, and a negative control
      routing the amount through float8 fails the test;
    - 1001 rows at the default page size give 1000 rows and a cursor, the
      cursor yields the last row with none, and every row is seen once;
    - the authz decision asked for, a denial (403), and a missing principal
      (401).

    access-control-svc's
    `internal/store/bank_transaction_read_permission_test.go` covers the
    registration and both down paths.

  *GetRawLineage / GetNormalizationVersion / ListNormalizationExceptions
  (2026-10-30).* The three queries this section previously left open.
  Routes: `GET /v1/banking/canonical-transactions/{id}/raw-lineage`,
  `GET /v1/banking/canonical-transactions/{id}/normalization-version` and
  `GET /v1/banking/mapping-exceptions[?status=][&limit=][&cursor=]`. Store:
  `PgStore.GetRawLineage`, `PgStore.GetNormalizationVersion`,
  `PgStore.ListMappingExceptions` in `internal/store/bnk0304_store.go`.
  - *GetRawLineage.* Joins `bank_transactions_canonical` through
    `bank_statement_lines` → `bank_statements` → `bank_connections`, the
    same path `listCanonicalTransactionsSQL` already uses. There is no
    per-transaction raw hash column in this schema (migration 004):
    `statement_content_hash` in the response is the whole statement file's
    hash (`bank_statements.content_hash`), not a per-line one;
    `raw_reference`/`bank_code` are the actual per-line raw evidence this
    service stores. The response is honest about this rather than inventing
    a per-transaction hash that doesn't exist.
  - *GetNormalizationVersion.* Returns `mapping_version` plus a fixed
    `caveat` string (`domain.MappingVersionCaveat`) restating A19 directly
    in the response: it is a per-line re-normalization counter, not a
    mapping-dictionary/parser/schema version, and a caller must not treat it
    as one. This does not fix A19 — the underlying weakness is unchanged —
    it only stops the query from implicitly overstating what the field
    means.
  - *ListNormalizationExceptions.* `mapping_exceptions` has no
    `legal_entity_id` column (it is a platform-scoped control queue), so
    there is no legal-entity filter or per-entity authz; authorized as
    `mapping.exception.approve` with an empty legal entity, the same
    posture `ApproveMappingException`/`CreateTransactionMapping` already
    use, since table 24 names no separate read permission for this queue.
    Keyset-paginated like `ListTransactions` (default/cap limit, opaque
    cursor); `status` is an optional allow-listed filter
    (OPEN/APPROVED/REJECTED), any other value is 400.
  - *Authorization.* Both `Get*` queries resolve the legal entity from the
    joined row *after* loading it (the caller never supplies one — the same
    load-then-authorize order `requireLegalEntityAuthz` uses for
    statements), then ask `bank.transaction.read` on it — the already-
    registered action from access-control-svc migration 000022, so no new
    migration was needed for these two routes.
  - *Tests:* `internal/store/raw_lineage_contract_test.go`, run through the
    real router and Postgres as a NOBYPASSRLS role: raw lineage traces to
    the seeded raw_reference/bank_code/statement content_hash; mapping
    version differs correctly between a superseded row and the correction
    that replaced it, and the fixed caveat string is always present; a
    denied `bank.transaction.read` returns 403 with nothing read;
    mapping-exception listing filters by status, isolates by tenant under
    RLS even with no legal-entity predicate, and a denied
    `mapping.exception.approve` returns 403 with nothing read.
- **A21. Normalization has no legal-entity authorization or independent
  mapping control.** Normalize, re-normalize and quarantine only require a
  principal; `BANKING_TRANSACTION_NORMALIZE` is defined but never checked.
  The handler binds the tenant from the header, but no legal entity, account
  or statement ownership is checked. A principal with no banking grant can
  normalize any line in the tenant. `CreateTransactionMapping` and
  `ApproveMappingException` are platform-scoped (`legal_entity_id = ""`);
  there is no check that the mapping author is different from the approver of
  a material mapping change, and `ReNormalizeTransaction` accepts any
  category string with no approval. Table 24's SoD line says “Mapping author
  cannot self-approve material mapping changes affecting financial
  interpretation where policy requires”; the exception path has
  maker-checker, but the mapping/re-normalization path does not.
- **A22. No canonical `QUARANTINED` state and no normalization-superseded
  event.** Table 24's state is `RawCaptured → Normalized / Quarantined`;
  canonical versions are immutable; mapping correction creates a superseding
  version. In this service an unknown code creates a `mapping_exceptions`
  row, not a canonical row with status `QUARANTINED`; there is no
  `SupersedeNormalization` command; and the outbox emits
  `banking.transaction.renormalized`, not
  `BankTransactionNormalizationSuperseded`. `BankTransactionQuarantined` is
  not emitted at all. A consumer that maps spec event names will not see the
  spec facts.
- **A23. State/precondition bugs around normalization and exceptions.** A
  second `NormalizeTransaction` on an already-NORMALIZED line hits the
  active-line unique index and surfaces as a generic 500, not a stable
  original result or `ErrInvalidTransactionTransition`. `QuarantineTransaction`
  inserts an OPEN exception without checking whether a canonical row already
  exists; approving that exception then inserts a second active canonical
  row and fails on the unique index (again a generic 500). Neither
  normalization nor approval checks that the owning statement is
  `ACCEPTED`; a line from a `RECEIVED` or `QUARANTINED` statement can be
  normalized. These are table 20/24 failure-semantics and state-model gaps,
  and they are reachable through the public routes.
- **A24. Canonical evidence is better than before but still incomplete.**
  This pass fixed the worst case: canonical `transaction_date`, `amount` and
  `currency` are now read from the immutable `bank_statement_lines` row, so
  a caller can no longer assert a different amount/date/currency. Caller
  assertions are optional and a mismatch returns 422. But `counterparty`
  remains caller-supplied enrichment, and the canonical row stores no raw
  line hash, no mapping-entry id/version, no timezone/sign decision and no
  exception evidence (table 25). The raw line itself is immutable, which is
  the right base; the lineage above it is not reproducible.
- **A25. Re-normalization has no downstream re-performance signal.**
  Table 24 says mapping correction “may trigger reconciliation
  re-performance”; table 23 makes the supersession chain authoritative.
  `ReNormalizeTransaction` updates the old row to `SUPERSEDED` and inserts
  the new one, but emits only `banking.transaction.renormalized`. There is no
  event for BNK-05, no `superseded_at`/reason, and no record that an existing
  reconciliation match used the prior canonical version. A correction can
  leave a certified BNK-05 match pointing at the old fact with no signal to
  re-run.
- **A26. Money was `float64` in the domain/API. — Closed 2026-12-01 (XC-04,
  `docs/architecture/phase3-financial-engine-tracker.md`).** Was: every
  BNK-03/04 money field was `float64`; ingestion cast line amounts through
  `float8[]` (Postgres keeps 15 significant digits: 98,765,432,109,876.53 was
  stored as …876.50); `NUMERIC(18,4)` rounded a fifth decimal (0.00001 stored
  as 0.0000; 12345678901234.5678 and .56781 both as .5680); and the balance
  guard summed floats within a 0.005 epsilon, which ACCEPTED real sub-cent
  differences (4 fils on a BHD statement, 0.0049 on a 4-dp feed) and
  QUARANTINED about 3% of exactly balanced statements near 1e13-1e14 (6,068
  of 200,000 simulated). Now: `internal/exact.Decimal` on every statement,
  line, canonical-transaction and assertion type; ingestion sends exact text;
  `ValidateStatement` decides `opening + SUM(lines) = closing` in SQL, exactly,
  with no tolerance, and quarantines with the exact figures; migration 013
  widens the four money columns to `NUMERIC` bounded by a CHECK (<= 12 dp,
  < 1e26) with a minimum-scale-4 trigger (B10); the accepted/ingested events
  carry every digit; three `bank-statement.ingested` balance fields inferred as
  `integer` are corrected to `number`. Also fixed: an empty statement's
  ingest result and event had `"lines": null`, violating the event contract.
  Tests: `internal/store/exact_statement_test.go` (red first for the
  predicted reasons; edge cases: empty, overdrawn, 2,000 tiny lines,
  malformed numbers, replay, event digits, exact assertion, rollback; the
  review report SQL); mutation check (a 0.005 tolerance put back fails three
  tests). Existing rows: report only (B12).

## B. Bounded decisions and what this pass changed

- **B1. BNK-02 projection and account binding.** `GetConnectionByID` and
  `ListConnections` now select `bnk02Columns` and use `scanConnection`, so
  `bank_account_id`, `provider_ref`, `consent_scope`, `token_lease_ref`,
  token expiry, health and region round-trip. `InitiateConnection` now
  verifies the BNK-01 account through `clients.BankAccountClient`, rejects a
  cross-entity account with 422, rejects an empty currency with 424, and
  stores the verified account currency instead of hardcoded USD. This also
  fixes treasury-svc's `ListConnectionOptions`, which previously filtered on
  a `bank_account_id` that the partial projection never returned.
- **B2. BNK-02 scope/expiry/suspend guards.** `domain.ScopeSubset` rejects a
  granted scope outside the recorded set on complete-authorization;
  `requireNewCredentialExpiry` rejects missing/past expiry on complete,
  refresh and rotate; `requireUsableCredential` rejects expired activation
  and reconnect from DEGRADED/SUSPENDED; `SuspendConnection` no longer calls
  the vault, because suspension is reversible and `ReconnectProvider` needs
  the lease.
- **B3. Scope check limitation.** `consent_scope` is seeded from requested
  scopes at initiation and then overwritten with the granted set. There is no
  separate `requested_scope` column, so after a partial grant a second
  reconsent cycle cannot re-add a scope that was originally requested but
  never granted unless it is still in the recorded set. The check is
  deliberately conservative; fixing it properly means persisting
  `requested_scope` (or a scope-version table) and deciding whether
  reconsent may widen the original request. This is called out at the
  handler and in A4.
- **B4. BNK-03 reprocess trigger exception.** Migration 008 replaces
  `reject_terminal_statement_mutation` with a rule that permits only
  `QUARANTINED → RECEIVED` with an empty `quarantine_reason` and every other
  header column unchanged. `ACCEPTED` and `REJECTED` remain terminal. The
  down migration restores migration 004 exactly.
- **B5. BNK-03 projection and batch insert.** `statementColumns` and
  `scanStatement` now include `content_hash`, `source_id`, `import_batch_id`,
  `status`, `quarantine_reason` and `created_by_principal_id`, and
  `ListStatements` returns them. `IngestStatement` replaces the per-line
  `INSERT ... RETURNING` loop with one set-based
  `INSERT ... SELECT FROM unnest(...)`, removing the N+1 network round trip.
  The replay path reuses the same statement and line population.
- **B6. BNK-04 raw values.** Normalize, re-normalize and approve now load
  the immutable statement line and always insert its date/amount/currency.
  `TransactionDate`/`Amount` became optional pointers; `Currency` is an
  optional assertion. A mismatch returns `ErrTransactionEvidenceMismatch`
  and HTTP 422. Tests cover both normalize and approval, including a caller
  who lies and a caller who omits the fields.
- **B7. Legacy routes remain.** The `/v1/banking/connections` and
  `/v1/banking/statements` compatibility paths were not removed or silently
  changed. They are documented in A8/A18 because removing a public route is
  a deployment/contract decision, and the BNK-03 legacy body has no lines to
  forward.
- **B8. Test harness can use a caller-supplied disposable database.** The
  embedded-Postgres `TestMain` now honors an existing `TEST_DATABASE_URL`
  instead of always starting its own instance. The full integration suite
  was run against a fresh `postgres:16-alpine` container; see section D.
- **B9. No event-taxonomy or access-control taxonomy changes.** The action
  strings are still service-local. The outbox event names are still
  implementation names (`banking.transaction.normalized`) rather than the
  spec's CamelCase facts. Changing either is a cross-service contract
  change, not a local fix.

- **B10. `NUMERIC` + CHECK with a minimum scale of four (XC-04).** The same
  choice as general-ledger-svc 000037 / bank-reconciliation-svc 000016, except
  the trigger pads to FOUR decimals, not two, because `NUMERIC(18,4)` printed
  four and the list/population endpoints and the population watermark digest
  are built from `amount::text`: every amount with <= 4 decimals reads back
  byte-identically, and only values the old column destroyed change. The
  down migration refuses while a value exists that `NUMERIC(18,4)` would round
  or can't hold.

- **B11. The statement guard has no tolerance (XC-04).** Opening + activity
  = closing is an arithmetic identity for a complete statement (Banking spec
  §9 "Statement opening + activity = closing"); any difference is a missing,
  extra or altered line. BNK-03: "balance inconsistency ... quarantines";
  ZS-CONTROL-001: a tolerance "never converts missing ... records into valid
  records". So the 0.005 epsilon is gone, not narrowed.

- **B12. Existing statements: report only (XC-04, user decision
  2026-12-01).** Rows stored before migration 013 are never rewritten or
  re-quarantined automatically ("No Silent State Change"; BNK-03
  "Reprocessing never changes original source evidence").
  `deployments/reports/xc04_statement_balance_identity.sql` (tested) lists
  live statements whose stored figures fail the identity, and
  `docs/runbooks/xc04-statement-balance-review.md` takes a person through
  comparing each with the raw file and acting through the BNK-03 commands.
  Also noted, not changed here: the legacy header-only route accepts a
  statement without checking opening = closing (tracker XC-05), and the
  BNK-03 ingest route refuses a statement with no lines, so a no-activity
  day can only arrive through that legacy route.

- **B13. `bank-statement-lines` population and a date window (BR-11b).**
  BNK-05 (bank-reconciliation-svc) consumes BNK-03's statement evidence
  rather than re-owning it (Banking spec authority table), so the control
  population contract gains `bank-statement-lines`: one record per statement
  line, every statement status (marked in `statement_status`, never
  pre-filtered), dated on the statement date, with the line's active
  NORMALIZED canonical transaction id as an attribute. Lines, not canonical
  transactions, so a line whose code mapping failed still counts. It requires
  `bank_account_id`. All three banking populations take optional
  `date_from` / `date_to` (inclusive, validated, `date_to` <= `period_end`),
  so a consumer reads one statement day instead of the whole history. Tests:
  `internal/store/statement_lines_population_test.go` (every status returned
  and marked, two statements on one day, exact declared totals, inclusive
  window, a statement status change moving the watermark, lines with no
  canonical transaction, empty day) and
  `TestControlPopulation_StatementLinesAndDateWindow` (param validation,
  `bank_account_id` required). Paging uses the existing shared cursor code,
  unchanged.

- **B14. `bank-statements` records carry `opening_balance` (BR-02b).** The
  closing balance was already the record `amount`; the opening balance is
  now an attribute, the exact stored text (no rounding: a 5-decimal value
  comes back as stored). It lets bank-reconciliation-svc re-check opening +
  lines = closing on the population it froze, and carry both balances into
  its balance proof. Additive: no existing attribute or the watermark
  changes (opening balances are immutable evidence). Test:
  `TestStatementsPopulation_CarriesOpeningBalanceExactly` (accepted and
  received statements); mutation check (rounding to 2 dp fails it).

- **B15. Statement amounts must fit the account currency (BR-01b,
  2026-12-02).** A statement records cash that actually moved, so every line
  amount and both balances may carry at most the account currency's ISO 4217
  minor units, and every line must be in the account currency. (ZS-DATA-001
  §18 lets a MoneyDecimal hold amounts *before* currency rounding; settled
  bank figures are after it.) `ValidateStatement` asks currency-registry-svc
  (REF-02, `GET /v1/currencies/{code}?as_of=<statement date>`, the units in
  force on that date, `internal/currency`) and quarantines a statement that
  fails, with one reason naming every problem (first five lines, then "and N
  more"; XC-04's identity mismatch included when it also fails), never
  rounding (BNK-03: "Reprocessing never changes original source evidence";
  anti-pattern "Guess unknown bank transaction semantics": ambiguous data
  quarantines). Significant decimals are counted with `min_scale` (stored
  text keeps at least four: `250.0000` is valid USD). A currency the registry
  doesn't know, or with no minor unit in force on the statement date, is a
  data problem: quarantined with that reason. A registry that can't answer
  (down, timeout, unexpected status, garbled or out-of-range answer, or no
  registry configured) is not: 503, the statement stays RECEIVED for a retry;
  an outage never quarantines a good statement. The state is checked before
  the registry is asked (unknown 404, not RECEIVED 409); the rule is resolved
  outside the validating transaction (currency and date are immutable
  evidence) and must name the account's currency (`ErrCurrencyRuleMismatch`
  otherwise). New config `CURRENCY_REGISTRY_URL` (k8s: the zoiko-finance FQDN;
  the short default does not resolve from zoiko-extensions). Existing
  statements: report only (user decision, as XC-04):
  `deployments/reports/br01b_statement_minor_units.sql` + runbook
  `docs/runbooks/br01b-statement-minor-units-review.md`. Tests:
  `internal/currency/client_test.go`, `internal/store/statement_precision_test.go`
  (JPY 0 / USD 2 / BHD 3 / CLF 4 both ways, balance-only problem, line in
  another currency, unknown currency, combined reason, bounded reason, wrong
  rule, report), `internal/handler/bnk0304_validate_test.go`; mutation checks
  on stored-vs-significant decimals, the currency check, the precision check,
  outage handling and the report. Test fixtures whose lines were not in their
  connection's currency (EUR/BHD lines on the USD fallback) now use a
  connection in that currency; the XC-04 identity tests pass a rule at the
  registry's maximum (6) so they keep testing the identity alone. Not
  covered: the legacy header-only route (XC-05) never validates.
- **B16. Inbound settlement record and the AR-08 receipt hand-off (D5; CTO directive ZS-BNK05-CTO-001; migration `014`; accounts-receivable-svc migration `001300`).** The specifications do not describe the inbound flow, so this follows the directive: Banking confirms settlement and classifies the credit; AR-08 owns the receipt; GL is reached only through the approved accounting contract when a receipt is applied, never from BNK-05. Interpretations a reviewer may reverse: (1) a settlement is recorded only on request (`POST /v1/banking/inbound-settlements`, `BANKING_INBOUND_SETTLEMENT_CONFIRM`), only for a NORMALIZED transaction on an ACCEPTED statement with a positive amount; nothing confirms automatically, which is why there is no separate flag on the Banking side; (2) the unique business settlement key is tenant, account, currency, exact amount, value date and the bank's own reference, falling back to the transaction itself when the bank gave no reference (two equal credits with no reference are not assumed to be one event); a second transaction with the same key is stored as a `DUPLICATE` row that emits no event; (3) a `CUSTOMER_RECEIPT` with no customer reference is `UNIDENTIFIED`, and AR never gives it a customer; (4) reversal is a linked compensating record (one per settlement, append-only, reverser must differ from the confirmer, duplicates not reversible), never an edit; (5) events go through the transactional outbox (`com.zoikosuite.banking.inbound-settlement.confirmed` / `.reversed`, legacy names alongside, schemas under `contracts/events/`); (6) AR consumes them behind `AR_INBOUND_SETTLEMENT_ENABLED` with an inbox keyed by event id, a settlement table unique by id, business key and bank transaction, and a dead-letter table (malformed or still failing after 8 attempts: parked, never dropped; replayable); (7) AR acts only on `CUSTOMER_RECEIPT`, links an existing receipt for the same bank transaction instead of creating a second (blocking it on an amount, currency or entity disagreement), blocks a receipt on reversal, and for already-applied cash raises a control exception instead of unwinding the application; a reversal that overtakes its confirmation is remembered so the confirmation creates no receipt. NOT built, needs owners: the GL posting and the accounting treatment of unapplied / unidentified cash (Accounting sign-off), the triage commands (the `ar08_unidentified_cash` table and aging data exist, nothing moves a row off `OPEN`), role assignment for the three new actions (registered by access-control-svc `000069`, no role template), and D5.2 (reconciliation and the receipt stay independent here). Verification: embedded-Postgres tests in both services (once-only confirmation and event, unidentified and non-receipt classes, final credits only, duplicate bank event, concurrent confirmation, linked reversal, append-only and tenant isolation in Banking; receipt once, unidentified triage, link and mismatch, reversal of unapplied and applied cash, out-of-order, key conflict, malformed and foreign messages, legacy envelope, concurrent delivery, tenant isolation, guards, dead-letter replay in AR) with mutations of the final-ness, credit, duplicate-key, self-reversal, inbox, conflict, classification, applied-detection, out-of-order, customer-guess, triage and mismatch predicates caught. Runbook: `docs/runbooks/d5-inbound-settlement.md`.

- **B17. The bank's value date on statement lines, canonical transactions and inbound settlements (tracker TR-05c1; CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; migration `015`).** T8: "For each transfer leg authenticate actual debit/credit settlement evidence and value/effective dates". Q18: "UTC BNK-07 status receipt date is not the accounting or bank value date ... do not fabricate date". BNK-04 lists "booking/value dates" on the raw and the canonical transaction; a line had one date, `posted_date`, which is the booking date. Decisions (user, 2026-12-24): a line the bank gave no value date for has none, and the booking date is never copied into it; TR-05c is split into c1 (this, Banking), c2 (payment-status-svc carries the statement line's dates on a statement-proven settlement) and c3 (treasury uses them per leg; the credit leg's evidence is Banking's confirmed inbound settlement). (1) **Ingest.** `POST /v1/banking/statements/ingest` takes an optional `value_date` per line, a calendar date written `YYYY-MM-DD` (no time, no zone: it is a banking day at the account's bank). Anything else (a timestamp, another order, 31 February, spaces, before 1900) is 400 naming the line (`lines[i]: value_date must be ...`), checked before authorization and before a raw file is stored; the store refuses the same on its own, because Postgres's `::date` would accept and reinterpret several of those forms. A replayed upload answers with the stored lines, value dates included. (2) **Stored once, copied, never edited.** `bank_statement_lines.value_date` (append-only, as every line column); `bank_transactions_canonical.value_date` is copied from its line by normalization, re-normalization and an approved mapping exception, and an insert guard refuses any other value (`check_violation`); 004's immutability rule now covers it. (3) **Reads and events.** The ingest answer and `bank-statement.ingested` lines, canonical transactions (`GET`, the list, raw lineage) and the `canonical-transaction.normalized`/`.renormalized`/`.confirmed` and `mapping-exception.approved` events carry `value_date`; it is **absent** (never null or empty) when the bank gave none. `transaction_date` is documented as the booking date. Schemas 1.1.0, additive. (4) **Inbound settlements.** `bank_inbound_settlements.bank_value_date` is the credit's value date, from its canonical transaction (same kind of insert guard), on the record and as `bank_value_date` in `inbound-settlement.confirmed` (absent when unknown). The existing `value_date` field is, despite its name, the transaction's booking date (equal to `booking_date`): it is part of the settlement key and AR-08 uses it as the receipt's value date, so it keeps its meaning; changing it would re-key every settlement. **Not here, recorded:** AR-08 receipts still take the booking date as their value date (accounts-receivable-svc, follow-up for its owner); the `bank-statement-lines` control population (B13) does not carry the value date (bank-reconciliation-svc reads booking dates; adding an attribute would need its population hash checked first); no statement-file parser fills it, since callers send parsed lines (camt.053 `ValDt`, MT940 `:61:` value date, BAI2 per the bank's profile); payment-status-svc reads it since TR-05c2 (its B15: a statement-proven settlement keeps the line's booking and value dates). **Legacy:** lines, transactions and settlements stored before `015` have no value date (unknown) and are not backfilled. **Rollback:** `015` down is refused while any value date is stored (it would destroy bank evidence); with none it restores 004's rule and drops the columns and guards. **Deploy:** run `015`; callers that can read the bank's value date send it. **Frontend:** show the value date beside the booking date where statement lines and canonical transactions are shown, and "not given by the bank" when absent. Tests: `internal/store/tr05c1_value_date_test.go` (value date through ingest, replay, the ingested event, normalize, GET, list, raw lineage and the normalized/confirmed events, and its absence through all of them; re-normalization and an approved exception; eight malformed forms refused with nothing written; as the application role: the canonical and settlement insert guards, an edited line and a supersession write that changes it refused, with controls; settlement record, retry, read and event with the key unchanged; `015` down refused with a value date stored, and down/up/up as the owner inside a rolled-back transaction, FORCE kept), `internal/handler/tr05c1_value_date_test.go`, `internal/domain/tr05c1_value_date_test.go`; the inbound-settlement contract example now carries `bank_value_date` (accounts-receivable-svc's example test passes with it). Mutation checks: 28 mutants over the date check, the handler, the store, the insert guards, the immutability rule and `015` down; 27 caught; one equivalent (dropping the explicit parse-error check: a failed parse yields year 1, which the 1900 floor already refuses; the check is kept for clarity). An earlier surviving mutant showed a redundant re-format check in the date parser, which was removed.

- **B18. Every refusal is an RFC 9457 problem document; a revoked connection and an unverifiable account carry their Banking §4 types (tracker TR-18b2b; ZS-API-001 §12, §33; ZS-SVC-E-001 §4).** Before: handlers answered `{"error": <sentence>}` as `application/json` with no machine code, the idempotency middleware and `TenantContext` `{"error": <code>, "message": ...}`, the envelope middleware `{"error","detail","violations"}`, and unknown routes chi's plain text. Now every refusal is `application/problem+json` with §12's members (`type`, `title`, `status`, `detail`, `instance`, `code`, `request_id`, `correlation_id`, `retryable`) through the shared `identity-envelope/apicontract`, in `internal/problem` (the same shape as treasury B52 and bank-reconciliation B68). (1) **Codes.** About 70 call sites now name a stable code (`writeErrorCode`): not-found per resource (`connection_not_found`, `statement_not_found`, `transaction_not_found`, `statement_line_not_found`, `mapping_exception_not_found`, `settlement_not_found`, `control_population_not_found`), `invalid_transition` for a lifecycle step the current state does not permit, `invalid_request_body`, `invalid_value_date`, `identity_missing`, `authorization_denied`/`authorization_unavailable`, the outage codes (`vault_unavailable`, `tokenization_unavailable`, `currency_registry_unavailable`), the query-contract codes (`unknown_query_parameter`, `duplicate_query_parameter`, `invalid_limit`, `invalid_cursor`), the mapping-exception and settlement refusals (`mapping_exception_not_open`, `self_approval_forbidden`, `mapping_already_exists`, `transaction_evidence_mismatch`, `transaction_not_final`, `settlement_conflict`, `settlement_not_reversible`, `settlement_not_a_credit`, `settlement_classification_invalid`, `settlement_invalid`, `self_reversal_forbidden`) and the BNK-02 ones (`region_not_allowed`, `region_policy_exists`, `scope_not_requested`, `connection_authorization_expired`, `bank_account_entity_mismatch`, `bank_account_currency_missing`). The rest (field validation, store failures) keep `writeError(w, status, msg)`: a msg that is already lower_snake (`missing_tenant_scope`, `store_unavailable`, `raw_file_storage_unavailable`) stays the code, and a sentence becomes `detail` under the status's own code (`apicontract.CodeForStatus`: `invalid_request`, `internal_error`, `service_unavailable`, ...). The pre-9457 `error` member is kept and equals `code`; the sentence moved from `error`/`message` to `detail`. The console's `readErrorDetail` folds `error`, `message` and `detail`, so it still shows the sentence, now prefixed by the code; no frontend code matches a connector sentence. treasury-svc and payment-initiation-adapter-svc read only the status of the connector's answers. (2) **§4 types (interim, reversible: a later mapping changes only `type`).** `connection_revoked` carries CONNECTION_REVOKED: every lifecycle command (complete-authorization, activate, refresh, trigger-reconsent/reconsent, suspend, revoke, reconnect, rotate-credential) on a REVOKED connection, whether the handler sees REVOKED before writing or the store's compare-and-set finds it REVOKED afterwards (new `domain.ErrConnectionRevoked`, which still matches `ErrInvalidConnectionTransition` under `errors.Is`, returned by `notFoundOrInvalidConnection`). A connection that is only in the wrong step (for example activate on REQUESTED) is `invalid_transition` with its own type, so a caller can tell "consent is gone" from "do the steps in order". `bank_account_unverified` carries BANK_ACCOUNT_UNVERIFIED: connection request whose bank account treasury-svc cannot vouch for (lookup failed, non-200, wrong tenant; still 424). **Not raised, by design:** STATEMENT_DUPLICATE — a re-uploaded statement (same connection, same `content_hash`) is answered with the original import (200), which §4's idempotency row and BNK-03 ("Duplicate/replayed source is idempotently rejected/replayed to stable result") allow; NORMALIZATION_AMBIGUOUS — an unknown bank code is quarantined behind a mapping exception (BNK-04: "quarantines rather than inventing semantics"), not refused. Both types stay unused here until a refusal that is that condition exists. (3) **Plumbing.** `apicontract.RequestID` runs before chi's RequestID, so the `request_id` in a problem and `X-Request-Id`/`Zoiko-Request-Id` are the caller's id or one minted id; `apicontract.EnvelopeRefusals` sits in front of the vendored envelope middleware (its body kept as extension members, the copy not forked); `apicontract.CaptureRequest` is the innermost middleware so handler error writers find the request through the idempotency recorder; unknown routes and wrong methods answer `route_not_found`/`method_not_allowed`. (4) **Idempotency replay.** Only status and body are stored, so a replay now labels a stored answer by its body: a 4xx/5xx body with a `type` and the same `status` replays as `application/problem+json`, anything else (successes, and refusals stored before this change as `{"error": ...}`) as `application/json`. A replayed refusal keeps the first request's `request_id`, as it is the first answer. **Found, not fixed (needs the Banking control owner):** (a) statement ingest (`POST /v1/banking/statements/ingest`) does not check the connection's status, so a REVOKED (or SUSPENDED) connection can still deliver statements; refusing it would raise CONNECTION_REVOKED, but whether a file received before revocation may still be ingested is a policy decision; (b) connection request does not check the BNK-01 account's `account_status` (the client decodes it, nothing reads it), so a connection can bind an account treasury-svc has not verified; which statuses permit binding is likewise a policy decision, and refusing would raise BANK_ACCOUNT_UNVERIFIED. **Deploy:** nothing to migrate; callers that parsed `error` as a sentence now get the code there (none found). **Rollback:** revert the change; stored idempotency answers replay as `application/json` again. **Docker:** the Dockerfile copies `identity-envelope/` and `_contract/` and the dockerignore admits them; pgx 5.9.2 to 5.10.0 through identity-envelope. Tests: `internal/problem/problem_test.go` (every member, §4 type and title, retryable outages, no request, unknown routes and methods, `CodeAndDetail` edge cases, the exact mapping, every coded call site lower_snake, no not-found or REVOKED left on a generic code, no handler writing its own body), `internal/handler/tr18b2b_problem_test.go` (all nine lifecycle routes on a REVOKED connection never reaching the store, seven wrong-step refusals, the store's revoked / invalid / not-found / failure answers, both bank-account refusals, a sentence as detail, writeError's code-versus-sentence split, missing principal and missing tenant, request and correlation ids end to end), `internal/idempotency/tr18b2b_problem_test.go` (mismatch, in-flight and store-outage problems, a stored problem replayed byte-identical as a problem, seven content-type cases); `internal/store/bnk02_store_test.go` now expects `ErrConnectionRevoked` (and still `ErrInvalidConnectionTransition` under `errors.Is`) for reconnect and re-revoke on a REVOKED connection. Mutation checks: 29 mutants over the problem writer, the code split, the §4 mapping, the revoked-versus-wrong-step choice in the handler and the store, the error's Unwrap, the idempotency replay label and refusals, and the tenant refusal; 29 caught (two first-run survivors, a dropped wrong-step detail and a code repeated as detail, closed by tightening the wrong-step test and adding a writeError split test).

- **B19. Certified rail calendar profiles and the execution-date eligibility check (tracker TR-15b4a; CTO directives ZS-FIN-CTO-003 Q4, ZS-FIN-CTO-002 T3; migration `016`; access-control-svc `000085`; runbook `docs/runbooks/tr15b4-rail-calendars.md`).** Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real dispatch. Banking-connector-svc owns timezone, holidays, cut-offs, value-date eligibility, effective dates, DST and update provenance; Operations maintains certified profile. Check at approval and dispatch. Distinguish requested value date from execution date; some rails cannot guarantee value date." Acceptance: "Unknown calendar, stale profile, unsupported date, holiday or missed deadline refuses; no silent roll forward; test DST, midnight, weekends and same-day cutoff." T3: "rail calendars with version, effective dates, timezone, exceptional closures and 24/7 capabilities ... Where missing/expired, block affected execution." Before: nothing modelled a calendar; treasury-svc refused every dispatch with `cutoff_unverified` (its R3 containment). TR-15b Q4 is split: **4a** (this, Banking: the certified profile and the check) and **4b** (treasury-svc asks it at approval and dispatch and binds the answer). Routes: `GET`/`POST /v1/banking/rail-calendars` (list `BANKING_RAIL_CALENDAR_READ`; propose `BANKING_RAIL_CALENDAR_MANAGE`, `Idempotency-Key` required), `GET /v1/banking/rail-calendars/eligibility?bank_identifier=&currency_code=&execution_date=` (READ, or an internal `X-Source-Channel: system` call, as treasury-svc will make), `GET /v1/banking/rail-calendars/{id}` (READ), `POST .../{id}/approve`, `.../reject` (note required), `.../revoke` (reason required) (`BANKING_RAIL_CALENDAR_APPROVE`); all at authorization-svc's `PLATFORM` scope, because these are a tenant's bank facts, not one entity's. Interpretations a reviewer may reverse: (1) **Key.** A profile is keyed by tenant, BNK-01 `bank_identifier` and currency (the key treasury's fee policies already use); `rail_code` is recorded but not part of the key, because no transfer chooses a rail yet. When a payment can pick a rail (PY-05), the key gains the rail. (2) **Holidays are pinned, not copied (user decision 2026-12-28).** A `BUSINESS_DAYS` profile names a REF-10 business calendar version in jurisdiction-rules-svc by code, version and the content digest the proposer reviewed. At proposal the service reads that version (`GET /v1/calendars/{code}/versions/{n}`, header-asserted identity, 3 s timeout) and refuses it unless it is `PUBLISHED`, its code, version and digest are the ones declared, its `effective_from` is on or before the profile's, and it lists holidays through the year of the profile's `effective_to`. A version that lists no holidays, or none in that year, would make every date there a business day only because nobody listed its holidays. The version is stored as a snapshot in the profile, so the checker approves exactly what will be applied and eligibility never depends on REF-10 being up. A holiday is a non-business day on its observed date (REF-10's rule). (3) **Finite window.** `effective_from`/`effective_to` are both required; outside the window the answer is `date_not_covered` (the "stale profile" of the acceptance), never a guess. Exceptional `closure_dates` must fall inside the window. (4) **`value_date_guaranteed` is required** and never defaulted. The profile and every decision carry it; what a payment does when it is false is treasury's decision (4b refuses meanwhile, recorded there). (5) **24/7.** `ALWAYS` rails have no cut-off, weekends or holidays, but closures still apply; they carry no holiday calendar (database-enforced shape). (6) **Governance.** Proposed by one principal, approved or rejected by another (refused in the service and by a CHECK). Terms never change: a trigger refuses any term update, any delete, an insert that is not PENDING and every transition except PENDING to ACTIVE or REJECTED and ACTIVE to REVOKED or SUPERSEDED. A change is a new profile with `supersedes_profile_id`; on approval the old one becomes SUPERSEDED in the same transaction. At most one ACTIVE profile per bank and currency covers a date: checked under an advisory lock per tenant, bank and currency at approval (the refusal names the profile in the way), and backed by an exclusion constraint (`btree_gist`). Revocation needs a reason and is final. The content digest (`v1:sha256:` over the canonical terms, snapshot included) is what a consumer binds. No events are emitted (as treasury's registers). (7) **The decision.** Checks run in a fixed order: date before today in the rail's time zone (`date_in_past`), window (`date_not_covered`), closure, weekend, holiday (`non_business_day` with `CLOSURE`/`WEEKEND`/`HOLIDAY` and the holiday's name), then the cut-off for a date that is today (`cutoff_passed`). No ACTIVE profile at all is `calendar_unknown`; two covering one date (prevented at approval) is `calendar_ambiguous`. Exactly at the cut-off counts as passed. The cut-off is a rail-local clock time: on a DST gap that skips it the answer is `cutoff_unresolvable`; on a fall-back that repeats it, the earlier instant counts (the stricter reading). `due_today` says the date is today, rail-local: a future date is eligible for approval but not for sending, so dispatch must require it (UTC midnight is not the rail's midnight: 23:30 UTC is already tomorrow in Tokyo). The answer is always 200 with the decision, the profile id and digest and the REF-10 version applied, `Cache-Control: no-store`, on the service's own clock (no "as of"). A refused date is never moved to another one. **Not here, recorded:** treasury's use of the answer (4b); payments sent through payment-initiation-adapter-svc payment runs are not checked by this change (follow-up for that owner); which roles hold the three actions (Round 2: Banking Operations maintains certified bank facts, Treasury/Accounting approve; no role template shipped); per-rail profiles (PY-05); a REF-10 version corrected after a profile pinned it changes nothing until a superseding profile is approved (by design: the approved snapshot is the evidence). **Rollback:** `016` down is refused once any profile was approved (ACTIVE, REVOKED or SUPERSEDED), since those are the evidence payments are checked against; with only PENDING or REJECTED rows it drops the table and the guard (`btree_gist` stays). **Deploy:** run `016` (creates `btree_gist` if missing) and access-control `000085`; set `JURISDICTION_RULES_URL` (compose: `http://jurisdiction-rules-svc:8082`); time zones are embedded (`time/tzdata`), because the alpine image has no zoneinfo. **Frontend:** a profile register (propose, approve, supersede, revoke) and the decision's reason, detail, `cutoff_at` and REF-10 version where a transfer's date is refused. Tests: `internal/domain/tr15b4_rail_calendar_test.go` (the decision table; rail-local today around Tokyo and New York midnight; London and New York cut-offs across both DST changes, the gap and the repeat; weekends; observed holidays; 24/7 with closures; proposal and snapshot rules; the digest; resolution of none, stale, one, two), `internal/clients/holiday_calendar_test.go` (published read and headers; not found, draft, wrong code or version, missing digest, bad body, 5xx, unreachable), `internal/handler/tr15b4_rail_calendar_test.go` (propose pins the version and is idempotent; refusals before REF-10 is asked; REF-10 refusals and outage; decisions and self-approval; reads; eligibility for a person and for a system call, `no-store`), `internal/store/tr15b4_rail_calendar_store_test.go` (embedded Postgres as the NOBYPASSRLS application role: snapshot stored and digest reproduced, retries and reused keys, maker-checker and the lifecycle, overlap refused and named, supersession and its validation at proposal and approval, adjacent windows, resolution for a date, tenant isolation, raw-SQL bypass of every term, decision and transition guard, the exclusion constraint, the NULL-safe CHECKs, RLS on insert, two checkers approving overlapping profiles at once (one wins, five rounds), `016` down refused and down/up/up inside a rolled-back transaction with FORCE kept); access-control `registered_actions_test.go` lists `000085`. The store tests found that three CHECKs passed when their expression was NULL (a BUSINESS_DAYS row with no cut-off, a decision with no decider, a revocation with no revoker); they were made NULL-safe before commit. Mutation checks: 69 mutants over the decision (each check, its order, rail-local today, the cut-off instant, DST, `due_today`), proposal and snapshot validation, the digest, resolution, the handler (actions, refusal mapping, strict body, required fields, the service clock, `no-store`, the system channel), the REF-10 client, the store (maker-checker, idempotency, overlap, supersession, resolution, revocation) and `016` (every CHECK, each trigger rule, the exclusion constraint, RLS, FORCE, down); 67 caught. Two survive alone by design: removing the advisory lock (the exclusion constraint then refuses the second approval) and removing the exclusion-error mapping (the lock never lets the constraint fire); removing both is caught by the concurrent-approval test. First-run survivors closed before commit: a future date before the window, a non-guaranteed rail's decision, a backwards window masked by its closures, a one-day boundary overlap, and four trigger rules that masked each other (each now has a statement only it refuses, checked by its message); a redundant `due_today` condition on the cut-off check (a later date's cut-off is always after now) was removed.

## C. Cross-service contradictions

### C1. BNK-05 assumes a BNK-03 import watermark and source identity that do not exist

`services/bank-reconciliation-svc/SPEC_DEVIATIONS.md` A12 says its
`statement.source_watermark` is “this service's `max(created_at)`, not
BNK-03's import watermark”, and B7 says “Until BNK-03 integration (A12), the
population's `source_watermark` is `max(created_at)` ... compare the wrong
clock.” That assumption is correct: this service has no
`import_watermark`, no source-file reference, no statement period, no
parser/schema version and no source row count. BNK-05 cannot complete A12 or
B7 against the current BNK-03 implementation. The `content_hash` it could
read is caller-supplied, not a hash of source bytes, so it is not a
substitute. **Do not treat BNK-05's watermark as integrated.**

### C2. Closed (2026-10-24) — BNK-05's canonical-read client did not satisfy this service's principal check

**Finding (2026-10-22).** `services/bank-reconciliation-svc/internal/banking/client.go` sent only
`X-Tenant-Id` to `GET /v1/banking/canonical-transactions/{id}`. This service's
handler calls `requirePrincipal`, which requires `X-Principal-Id`, before
looking up the transaction (`internal/handler/bnk0304_handler.go`, the
`GetCanonicalTransaction` handler). An internal service call that does not
pass through a gateway that injects the header will receive 401, and BNK-05
will map that to `ErrBankingConnectorUnavailable`; every canonical match
verification fails closed. This is a concrete contradiction between the
BNK-05 survey's assumption that the canonical read is usable and this
service's read guard. The fix is a cross-service decision: pass the
originating principal through BNK-05's client, or introduce an explicit
service-to-service identity that this service accepts. Do not remove the
principal requirement just to make the call succeed.

**Resolution.** The first option: BNK-05 now forwards the originating
principal, which every one of its four canonical-verification entry points
(`MatchStatementLine`, `ProposeMatch`, `ConfirmMatch`, `RunAutomaticMatching`)
had already resolved through `requirePrincipal` before calling
`verifyCanonicalMatch`. The defect was entirely on the client side; this
service's handler and its principal requirement are unchanged.

- `banking.Client.GetCanonicalTransaction` takes `principalID` as a required
  argument and fails closed, without sending, when it is empty.
- The client sends the §4 envelope with the vendored `envelope` header
  constants, the same set `envelope.Resolver` sends on its own outbound call.
  That set is tenant, principal, correlation id and request id (propagated
  from the inbound envelope) and `X-Source-Channel: system`. Sending only the
  principal would have fixed today's 401 but left the call refused with 400
  `envelope_incomplete` once this service runs `ZS_ENVELOPE_ENFORCEMENT=strict`.
  The cross-process run below confirmed this.
- `ConfirmMatch` forwards the **checker's** principal, not the proposer's,
  because the re-verification is a read made on the checker's behalf.

Tests:

- **This service:** `internal/store/canonical_read_contract_test.go`
  (`TestCanonicalTransactionRead_CrossServiceContract`) runs the real handler,
  the `cmd/server` middleware stack and a real Postgres row under RLS. It
  asserts 401 with no principal, and 200 for exactly the reconciliation
  client's header set under both `write-strict` and `strict`. It also asserts
  that strict refuses a bare tenant+principal read with 400.
- **bank-reconciliation-svc:** `internal/handler/canonical_principal_test.go`
  covers all four entry points.
- **Cross-process:** `internal/handler/connector_e2e_test.go` (integration
  tag) drives the real BNK-05 handler and client against a running
  banking-connector-svc binary. It failed before the fix (401 → 503
  `banking_connector_unavailable`) and passes after.

**Observed while verifying, not fixed (out of C2's scope).**

- `GET /healthz` on this service answers 401, because `middleware.TenantContext`
  runs before the health route and refuses a request with no `X-Tenant-Id`.
  The envelope middleware exempts the probe paths, but the tenant middleware
  does not, so an orchestrator liveness probe without a tenant header fails.
- C4's treasury client still sends only `X-Tenant-Id`. That works today only
  because `ListConnections` is unauthenticated (A1), and becomes this same
  defect the moment read authz is added.

### C3. BNK-05 assumes mapping-version reproducibility and a re-performance signal

BNK-05's canonical client decodes `MappingVersion`, and its survey relies on
BNK-03/04's canonical fact. This service's `mapping_version` is only a
per-line re-normalization counter (A19); there is no mapping-registry
version and no `BankNormalizationVersion` table. `GetNormalizationVersion`
now exists (A20, closed 2026-10-30) and returns `mapping_version`, but
honestly — with a fixed `caveat` string saying it is that counter, not a
mapping/schema version — so calling it does not give BNK-05 reproducibility
A19 itself still lacks. There is also still no
`BankTransactionNormalizationSuperseded` event (A22/A25). BNK-05 can read
the current canonical amount/currency (now derived from the raw line) and
can now call `GetNormalizationVersion`, but still cannot prove which
mapping produced a row or learn that a correction superseded a fact it
already matched. A mapping correction can leave a BNK-05 match/certificate
pointing at the old canonical version with no re-performance trigger. This
is a real cross-service gap that a query alone cannot close — it needs the
versioned mapping registry A19 names.

### C4. BNK-08/BNK-01's `ListConnectionOptions` claim was false before this pass and is only partly true now

`services/treasury-svc/SPEC_DEVIATIONS.md` marks BNK-01's
`ListConnectionOptions` as “Done — live from banking-connector-svc, fails
closed.” Before this pass that was not true: `GetConnectionByID` and
`ListConnections` selected only the original nine columns, so
`bank_account_id` was always empty and the treasury client's account filter
returned no options. The full projection is fixed now, so BNK-02-created
connections appear. Two caveats remain: legacy `CONNECTED` rows have no
`bank_account_id` and are still invisible, and `ListConnections` has no read
authorization (A1). Treasury's client also sends only `X-Tenant-Id`; it
works today only because this read is tenant-scoped and unauthenticated. If
BNK-02 read authz is added, treasury's client must carry a principal or a
service identity.

### C5. BNK-08's cash-position source assumption remains true

`services/treasury-svc/SPEC_DEVIATIONS.md` A9 says “Nothing ingests BNK-03
statement balances or BNK-07 settlement movements,” and BNK-08's cash
position is built from a zero placeholder. This service does not contradict
that statement: BNK-03 emits only `bank-statement.ingested` (A16), and the
event does not represent an accepted statement or a balance feed. There is
no `BankStatementAccepted` event and no consumer in treasury-svc. BNK-08
cannot close A9 by consuming the current BNK-03 event set; a new accepted/
balance event or a synchronous read of accepted statements is required.

### C6. BNK-06

`services/payment-initiation-adapter-svc/SPEC_DEVIATIONS.md` makes no
BNK-02/03/04 dependency claim; its bank-facing path is the provider adapter
through BNK-09/treasury, not this service. No direct contradiction was found.
The future risk is that BNK-06's payment attempts do not consult BNK-02's
connection status: a REVOKED or SUSPENDED connection does not itself block a
payment attempt. That gate belongs to BNK-09/payment authorization today, so
the absence is not a BNK-06 spec violation, but the two profiles should not
be wired together without the credential-version/authorization evidence in
A5.

### C7. Adjacent consumers that depend on the canonical fact

`services/accounts-receivable-svc/internal/ar08/source.go` treats a positive
canonical amount as money received and only accepts `NORMALIZED` as final.
This pass makes the canonical date/amount/currency derive from the raw line,
which is the right direction. The remaining AR-08 risk is the same mapping/
lineage gap as C3: it cannot verify the mapping version or raw hash behind
the canonical row. This is not a BNK-02/03/04 contradiction, but it is the
same missing evidence chain.

## D. Verification performed

- `gofmt -w` on the changed Go files.
- `go build ./...` — pass.
- `go test -count=1 ./...` (unit/handler/store, non-integration) — pass.
- Full integration suite against a fresh disposable `postgres:16-alpine`
  container named `banking-it-20261022` on `127.0.0.1:55446`, database
  `banking_it`, with `TEST_DATABASE_URL` set explicitly:
  `go test -tags=integration -count=1 -timeout=600s ./...` — pass.
- Targeted integration tests:
  - `TestBNK02_ConnectionQueries_ReturnFullProjection`
  - `TestBNK03_ReprocessQuarantinedStatement_AllowsOnlyNarrowReset`
  - `TestBNK03_ListStatements_ReturnsIngestionEvidence`
  - `TestBNK03_IngestStatement_BatchPersistsEveryLine`
  - `TestBNK04_NormalizeTransaction_UsesRawEvidenceAndRejectsMismatch`
  - `TestBNK04_ApproveMappingException_UsesRawEvidence`
  — all pass.
- New BNK-01 client tests:
  - `TestBankAccountHTTPClient_VerifyBankAccount_DecodesTreasuryDetail`
  - `TestBankAccountHTTPClient_VerifyBankAccount_RejectsTenantMismatch`
  - `TestBankAccountHTTPClient_VerifyBankAccount_FailsClosedOnNon200`
  — all pass.
- New handler tests:
  - `TestBNK02_InitiateConnection_BindsVerifiedLegalEntityAndCurrency`
  - `TestBNK02_InitiateConnection_RejectsAccountFromAnotherLegalEntity`
  - `TestBNK02_CompleteAuthorization_RejectsScopeExpansion`
  - `TestBNK02_CompleteAuthorization_RejectsExpiredToken`
  - `TestBNK02_ActivateConnection_RejectsExpiredCredential`
  - `TestBNK02_SuspendConnection_DoesNotRevokeReversibleCredential`
  - `TestBNK02_ReconnectConnection_RejectsExpiredCredential`
  — all pass.

The integration harness’s original embedded-Postgres path was also exercised
before the container run; both are disposable. No shared development
database was used.

### C2 fix verification (2026-10-24)

- **Database:** a fresh disposable `postgres:16-alpine` container
  (`c2-contract-pg`, `127.0.0.1:55433`). It held three databases:
  `banking_test` for this suite, `recon_test` for bank-reconciliation-svc and
  `connector_e2e` for the cross-process run. No shared development database
  was used.
- **Build and vet:** `go build ./...`, `go vet ./...` and
  `go vet -tags=integration ./...` all pass.
- **Test suites:** `go test -count=1 -p 1 ./...` and
  `go test -tags=integration -count=1 -p 1 ./...` both pass with
  `TEST_DATABASE_URL` set. The integration run had 79 passes and no skips.
- **Migrations for the cross-process run:** applied file by file with
  `psql --single-transaction -v ON_ERROR_STOP=1`.
- **Connector binary:** connected as a `NOSUPERUSER NOBYPASSRLS` role and was
  run twice, once in the default `write-strict` mode and once with
  `ZS_ENVELOPE_ENFORCEMENT=strict`. bank-reconciliation-svc's
  `TestCanonicalMatch_AgainstRealBankingConnector` passed against both.
- **Negative control:** with the client's `X-Principal-Id` line removed, the
  same test failed with `status 401: {"error":"X-Principal-Id header is
  required"}` and the match returned 503.

## E. Priority for the next pass

1. **P0 — BNK-03 source evidence.** Add a `BankStatementSource`-shaped table
   with raw payload/reference, computed SHA-256, source id, batch id, period,
   parser/schema version, row count/control totals and watermark; compute
   the hash server-side; use the source id/batch id in idempotency; add
   `GetStatementRawReference`, `GetIngestionEvidence` and
   `GetImportWatermark`. This unblocks BNK-05 A12/B7 and the raw-evidence
   negative paths.
2. **P0 — BNK-05 canonical lineage.** The principal half is done (C2,
   closed 2026-10-24). Remaining: add `mapping_version`/normalization
   version lineage and a superseded event/re-performance signal (C3).
3. **P0 — BNK-04 mapping registry.** Introduce immutable mapping versions or
   a `BankNormalizationVersion` row per canonical transaction; store the
   mapping id/version, parser/schema version and raw hash; make
   re-normalization and approval reproduce the same snapshot.
4. **P1 — authorization coverage.** Add read actions, legal-entity checks on
   BNK-03/04 commands, `statement.quarantine.manage`, `statement.raw.read`,
   `bank.transaction.normalize` and `bank.transaction.read`, and register the
   action strings in the access-control taxonomy.
5. **P1 — lifecycle/events.** Emit the spec event names for BNK-02
   activated/degraded/reconsent/revoked/rotated, BNK-03 accepted/quarantined/
   rejected/superseded, and BNK-04 quarantined/normalization-superseded.
   (The missing table-23 queries are done — A20, closed 2026-10-30.)
6. **P1 — legacy bypasses.** Delegate or deprecate `POST
   /v1/banking/connections` and `POST /v1/banking/statements`; do not leave a
   header-only `ACCEPTED` path or a consent-free `CONNECTED` path.
7. **P2 — money/format.** Move money to integer minor units or a decimal
   type; add declared row counts/control totals and period validation; add a
   canonical `QUARANTINED` state if the product wants the spec state exactly.

## F. Files changed in this pass

A20 GetRawLineage/GetNormalizationVersion/ListNormalizationExceptions
(2026-10-30): `internal/handler/bnk0304_handler.go`,
`internal/store/bnk0304_store.go`, `internal/store/store.go`,
`internal/domain/bnk0304.go`, and
`internal/store/raw_lineage_contract_test.go` (new). No new migration: both
`Get*` routes reuse the already-registered `bank.transaction.read` action
(access-control-svc migration 000022); `ListNormalizationExceptions` reuses
the already-checked `BANKING_MAPPING_EXCEPTION_APPROVE` action.

A20 ListTransactions (2026-10-27): `internal/handler/bnk0304_handler.go`,
`internal/store/bnk0304_store.go`, `internal/store/store.go`,
`internal/domain/bnk0304.go`, migration 009, and
`internal/store/list_transactions_contract_test.go` (new); access-control-svc
migration 000022 and its test.

C2 fix (2026-10-24): `internal/store/canonical_read_contract_test.go`
(new) and this register. No production code in this service changed.

Original survey (2026-10-22):

- `internal/clients/bankaccount.go` — BNK-01 currency/entity fields and doc.
- `internal/clients/bankaccount_test.go` — treasury response-shape regression
  test for the account binding.
- `internal/clients/vault.go` — suspension no longer revokes the lease.
- `internal/domain/service.go` — currency, `ScopeSubset`, statement evidence
  fields.
- `internal/domain/bnk0304.go` — raw-evidence assertion types and optional
  date/amount/currency.
- `internal/handler/bnk02_handler.go` — entity/currency binding, scope
  subset, expiry and suspend/reconnect guards.
- `internal/handler/bnk0304_handler.go` — evidence-mismatch HTTP mapping.
- `internal/store/bnk02_store.go` — verified currency insert.
- `internal/store/pg_store.go` — full BNK-02/03 projections.
- `internal/store/bnk0304_store.go` — set-based line insert, raw-evidence
  canonical writes, reprocess reset.
- `deployments/migrations/008_allow_bnk03_quarantine_reprocess.up.sql` and
  `.down.sql` — narrow reprocess trigger exception.
- `internal/handler/bnk02_handler_test.go` — BNK-02 handler regression tests.
- `internal/store/bnk02_store_test.go` — full-projection regression test.
- `internal/store/bnk0304_store_test.go` — reprocess, evidence, batch and
  raw-value tests.
- `internal/store/main_integration_test.go` — caller-supplied disposable DB
  support.
- `internal/store/outbox_events_test.go` — updated for optional assertions.

## G. Account-number tokenization — client side only, off by default (2026-11-11)

### G1. The gap

Security, Privacy, Residency & Cryptographic Architecture Standard §14
requires tokenization of restricted identifiers ("Business services use token
whenever raw value is unnecessary"). Bank details are **S3 Restricted**:
"tokenization where practical; detokenization/decrypt evidence".

This service stores `bank_connections.account_number` as the raw value
(`internal/store/pg_store.go`, `CreateConnection`). The raw number also rides
in the `banking.connection.created` event payload, because `BankConnection`
serializes `account_number`.

### G2. What this pass adds

- **Client.** `internal/tokenization` holds a client (`Client`), a
  deterministic `Fake` for tests and local development, and a `Tokenizer`
  interface. It mirrors `internal/authz`.
  - It fails closed. Unreachable, non-200, an undecodable body, an empty
    token, or a token equal to the raw value all return
    `ErrTokenizationServiceUnavailable`.
  - A detokenization 403 is the distinct `ErrDetokenizationDenied`.
- **Write path.** With `TOKENIZATION_ENFORCED=true`, `CreateConnection`
  tokenizes the account number before its transaction opens. The token is
  what is stored, carried in the event and returned.
  - If tokenization fails or no tokenizer is configured, the write is
    refused and nothing is written. There is deliberately no "store it raw"
    fallback.
- **Off by default.** With `TOKENIZATION_ENFORCED` unset or `false`, behaviour
  is unchanged: the raw value is stored, evented and returned exactly as
  before, and the tokenizer is never called. That is a regression test, not
  an assumption.
- **Strict flag.** `TOKENIZATION_ENFORCED` is parsed strictly
  (`Config.Validate`). Any value other than `true`, `false` or unset refuses
  to start. `AUTHZ_MTLS_ENABLED`-style `== "true"` parsing would read a typo
  as "off", which for a protection flag is fail-open.

### G3. The endpoint contract — proposed 2026-11-11, implemented 2026-11-12

This contract was first written as a proposal, before key-management-svc had
a vault. key-management-svc now implements it (its
`internal/handler/tokenization.go`, migration 000001, and its own
SPEC_DEVIATIONS.md), and `internal/tokenization/client.go` matches:

```
POST /v1/tokenize
  headers: X-Tenant-Id, X-Principal-Id, X-Legal-Entity-Id (required),
           X-Correlation-ID, + the §4 envelope (X-Request-Id,
           X-Source-Channel, X-Purpose-Context, Idempotency-Key)
  body:    {"value": "<raw>", "classification": "S3_RESTRICTED"}
  200:     {"token": "<uuid>"}

POST /v1/detokenize
  headers: as tokenize
  body:    {"token": "<uuid>"}
  200:     {"value": "<raw>"}
  403:     no TOKEN_DETOKENIZE grant (SEC-T15), or not this tenant's token
           (SEC-T29); a token that does not exist is the same 403
```

Paths, bodies, the tenant/principal/correlation headers and the meaning of a
detokenize 403 are unchanged from the proposal. Three things changed on this
side when the server was built:

- **The §4 envelope.** key-management-svc refuses a POST without it in its
  default write-strict mode, so the proposal's three headers alone would have
  been refused with 400. The client now sends the full envelope, as
  `internal/authz` and other service-to-service clients do.
- **Legal entity.** The vault authorizes `TOKEN_CREATE` at the caller's legal
  entity and `TOKEN_DETOKENIZE` at the one stored with the token, so `Scope`
  carries `LegalEntityID` (the connection's) and a request without one is
  refused before calling.
- **Principal on tokenize.** Required by the vault on both routes; the client
  now refuses a tokenize with no principal rather than sending it optionally.

### G4. A migration state with an end, not a permanent toggle

`TOKENIZATION_ENFORCED` stays `false` (compose:
`docker-compose.phase7.yml`). key-management-svc now implements the two
endpoints, but that removes only the first prerequisite. This has the same
shape as authorization-svc's `ZS_ENVELOPE_ENFORCEMENT` rollout. Before it is
turned on:

1. **Grants.** The principals that create connections need `TOKEN_CREATE` in
   authorization-svc at their legal entity, or every enforced write is
   refused (fail closed). `TOKEN_DETOKENIZE` goes only to the readers that
   genuinely need the raw number (SEC-T15). Tenants must be UUIDs: the vault
   refuses any other tenant, and this service's tests still use string
   tenants against the Fake.
2. **Readers.** They return the stored token, so the read surfaces must be
   revisited.
   - `maskSensitiveFields` masks the token's characters, not account digits.
   - `IBAN` is filled from `AccountNumber`.
   - Any caller that needs the raw number must detokenize under the separate
     elevated authorization SEC-T15 requires. This pass adds the client
     method but wires no read path to it.
3. **Existing rows.** They keep raw values. Backfilling them through the
   tokenizer is separate, one-off work.
4. **Column width.** The token must fit `account_number VARCHAR(128)`. A
   longer one fails the insert, which refuses the write, so this is safe but
   needs checking against the real token format.

### G5. Verification

- `internal/tokenization/client_test.go`:
  - the request shape;
  - fail-closed on 500, 404, undecodable body, empty token, a
    token-equals-value echo and an unreachable service;
  - the distinct detokenization denial;
  - unbindable requests refused without a call;
  - the Fake's determinism, tenant binding and failure injection.
- `internal/store/tokenization_test.go` (`-tags integration`, real Postgres,
  app role):
  - enforced stores, events and returns the token, and only the same tenant
    detokenizes it;
  - a failed or impossible tokenization writes no row and no event;
  - not-enforced writes exactly what a store built without the option
    writes, and never calls the tokenizer.
- Two deliberate breakages were each caught: a raw fallback on failure, and
  enforcement ignored.
- `internal/config/config_test.go`: strict flag parsing and the default URL.

### G6. Enforcement connected to real data (2026-11-13)

G4's prerequisites, done. Enforcement is still **off by default**; it is now
safe to turn on.

**1. Read precedence: a side table, not a shape.** Tokens live in
`bank_connection_account_tokens` (migration 010), one row per connection:
the token, the masked display form, and `source` (`WRITE` or `BACKFILL`).
- **A row there means TOKENIZED.** `account_number` is never read as a bank
  number for that connection.
- **No row means a LEGACY raw value**, read exactly as before.
- The discriminator is the row's presence, never what the stored string looks
  like.
- It is not a column on `bank_connections` because migration 003's trigger
  refuses **every** update to a REVOKED connection. A column could never be
  backfilled for revoked rows, which still hold raw numbers, without
  loosening that trigger. The side table needs only INSERTs, so the trigger
  is untouched.
- The table is append-only (its own trigger) and RLS-forced.
- `bnk02Columns` reads it through correlated subqueries, so every connection
  query gets the precedence input. `domain.BankConnection.Tokenized()` is the
  rule in code.

**2. Writes.** With `TOKENIZATION_ENFORCED=true`, `CreateConnection` writes
the token row in the connection's own transaction, so the connection and its
token commit together or not at all. It also tokenizes `iban`. The handler
fills `iban` from the account number, and on 2026-11-12 it went out **raw**
in the `connection.created` event while `account_number` was tokenized. That
is now fixed and covered by a test.

**3. Reads.**
- **Masked view (get, list, and a tokenized create's response).** It shows
  the stored masked form, computed from the raw number when the token was
  written. It never calls the vault.
  - Masking the stored value instead would show the token's own last
    characters as if they were account digits.
  - Detokenizing on every read would need `TOKEN_DETOKENIZE` for every
    reader, which is the broad grant SEC-T15 rules out, plus one audit event
    per row per list.
  - Decided with the requester. The task brief had said "detokenize, then
    mask".
- **Full number:** `GET /v1/banking/connections/{id}/account-number` (and
  `/accounts/{id}/...`), new. The caller must hold `TOKEN_DETOKENIZE` at the
  connection's own legal entity, and this service checks that itself, so a
  legacy raw row is no easier a route to the number. A tokenized connection
  is then detokenized under the caller's own principal, so the vault's
  grant check, tenant binding and audit event all apply.
  - Fails closed: a vault refusal is 403; an unreachable or unconfigured
    vault is 503; the token is never returned as the number.
  - `Cache-Control: no-store`.
- `cmd/server` builds the tokenization client whenever
  `TOKENIZATION_SERVICE_URL` is set, not only when enforced. A connection
  tokenized while enforcement was on stays tokenized after it is turned off.

**4. Backfill: `cmd/tokenize-backfill`.** A tool, not a migration: each row
needs a round trip through key-management-svc, which SQL cannot make, and it
must be run deliberately by someone holding the grants. Its guarantees:
- **Round trip first.** Each legacy row is tokenized, then detokenized and
  compared exactly with the raw value. Every row is verified before
  anything is written.
- **All or nothing.** Any failure writes nothing. The token rows go in as
  one transaction.
- **Refuses an RLS-bound database role,** which would see no rows and report
  success.
- **Re-runnable.** Its Idempotency-Key is `row id + principal`. It must
  include the principal: the 2026-11-13 live run showed that one refused
  attempt by an under-granted principal otherwise made the vault answer
  every later run by the right principal with 409.
- **`bank_connections` is never updated,** and revoked connections are
  backfilled like any other.
- Run it as `go run ./cmd/tokenize-backfill -database-url <migration role>
  -tokenization-url <kms> -principal svc-tokenization-backfill [-dry-run]`.

**5. Enabling it.**
- **Grants:** `deployments/scripts/seed-demo-rbac.ps1` gives the demo
  principals `TOKEN_CREATE` (and `BANKING_CONNECTION_CREATE`) and creates two
  narrow `TOKEN_DETOKENIZE` roles, on the legal entity only.
- **Locally:** `export TOKENIZATION_ENFORCED=true` before `docker compose -f
  deployments/docker-compose.phase7.yml up`. The compose default stays
  `false`.
- **Init fix:** `init-db-phase7.sh` applied only `001_init.sql` for this
  service, so a fresh phase-7 volume had no outbox (the service refused to
  start) and would never have had 010. It now applies every migration in
  order.

**6. Live run, 2026-11-13.** Native processes against Postgres 16:
authorization-svc, key-management-svc and this service, with real HTTP
throughout.
- **Legacy row:** written raw by the pre-task binary. 010 applied, then the
  backfill.
- **Refusals first, nothing written:** an RLS-bound role was refused; the
  demo principal, which lacks `TOKEN_DETOKENIZE`, failed the round trip.
- **Real backfill:** dry run, then the run itself (1 tokenized), then a
  re-run (0 candidates).
- **New connection under enforcement:**
  - **Database:** `account_number` and the event's `account_number`/`iban`
    are the token; no row holds the raw value.
  - **Masked view:** `******************5432` for the new connection,
    `******************6819` for the backfilled one.
  - **Full-number route:** the reader gets the exact number for both rows;
    the demo principal gets 403.

**7. Still open.**
- **Raw column kept.** `bank_connections.account_number` still holds the
  raw value for **backfilled** rows. Dropping or overwriting it is a
  separate decision, the same "don't delete evidence" discipline as the
  outbox migrations.
- **Orphan vault tokens.** A refused backfill attempt leaves its tokens in
  the vault: encrypted, unreferenced, append-only.
- **List/get authorization.** Those routes still have no read authorization
  (A1). Only the new full-number route does.

**8. A pre-existing routing bug fixed.**
`RegisterBNK02Routes` mounted its own subrouter at
`/v1/banking/connections`, which captured `POST /v1/banking/connections`,
`GET /v1/banking/connections/{id}` and (new) `.../account-number` from
`RegisterRoutes` and answered **404** in the assembled server. Only the
`/accounts` aliases worked, although the BNK-02 table above lists
`GetConnection` as "Done".
- Found when the live run's first create returned 404.
- The routes are now registered by full path.
- `TestAssembledRouter_ConnectionRoutesAreReachable` assembles them as
  `main.go` does, and fails on the old registration.

**9. Verification.**
- **Tests:**
  - `internal/store/backfill_test.go`: tokenizes every legacy row,
    including a REVOKED one and skipping an empty one; a round-trip mismatch
    writes nothing; a tokenize failure writes nothing; the RLS-bound role is
    refused; a dry run writes nothing; an enforced create writes its token
    row with no raw value in the event; token rows are append-only; a
    backfilled row reads like a new one.
  - `internal/handler/tokenized_read_test.go`: the masked view and the
    full-number route's grant, vault-denied, vault-down and unconfigured
    cases, and a legacy row.
  - `internal/handler/assembled_router_test.go`.
- **Deliberate breaks, each caught:**
  - round-trip comparison removed;
  - RLS-role check removed;
  - raw `iban` left in the event;
  - masked view masking the token;
  - the route's own grant check removed;
  - the token served on a vault failure;
  - the subrouter mount restored.

## H. A confirmed bank transaction is announced as evidence (tracker PY-06, 2026-12-12)

- **The gap.** BNK-07 must cross-check a payment against bank statement evidence ("Provider request/status <->
  bank statement/transaction finality cross-check"), but nothing announced when a canonical transaction became
  evidence. `banking.transaction.normalized` fires before the statement may be accepted, and it carries neither the
  line's bank reference nor the bank account.
- **The event.** `com.zoikosuite.banking.canonical-transaction.confirmed` (legacy `banking.transaction.confirmed`,
  schema under `contracts/events`) says: this NORMALIZED transaction is on an ACCEPTED statement. Its payload is the
  transaction id, statement, line, connection, legal entity, bank account, transaction date, the exact signed amount as
  text (negative is money out), currency, the line's raw reference and the mapping version.
- **Exactly once per transaction.** It is enqueued in the same transaction as whichever step completes the pair:
  `NormalizeTransaction` on an accepted statement, `AcceptStatement` (one per transaction already normalized on it), or
  `ReNormalizeTransaction` on an accepted statement (the superseding transaction, same line facts). Normalize and
  re-normalize take `FOR SHARE` on the statement row and acceptance updates it, so the two are ordered and neither
  can miss the other. A quarantined (never normalized) line is not announced.
- **Choices a reviewer may reverse.** (1) A new event rather than enriching `normalized`: a consumer of the confirmed
  event never has to join normalization and acceptance itself. (2) The amount is a string, not a JSON number like the
  older events, so no consumer reads it through a float.
- **Tests.** `TestConfirmedTransaction_AnnouncedWhenBothNormalizedAndAccepted`: nothing before acceptance, one event with
  every field at acceptance, none for an unmapped line, one at normalize after acceptance, one for a re-normalization;
  the suite's contract check validates the payload against the schema.

- **B20. The authorization question names the caller's tenant (found by the TR-15b4a manual E2E, 29 Dec 2026).** The client in `internal/authz` sent only the principal, the legal entity and the action. At `PLATFORM` scope authorization-svc has no legal entity to resolve a tenant from, and for an approval it evaluates the tenant's authority limits, which it refuses to do without one (`ErrTenantScopeRequired`). So approving, rejecting and revoking a rail calendar profile (B19) always answered `503 authorization_unavailable` against the real service; the tests' stand-in granted without a tenant. Now `CheckAllowed` sends the request's verified tenant as `X-Tenant-Id`, the 5-second decision cache is keyed by it too (one principal's grant in one tenant never answers for another), and authorization-svc's `403` (the legal entity is outside the tenant) is a denial, not an outage. The same omission also let a `PLATFORM`-scope grant count in the wrong tenant: asked without a tenant, authorization-svc granted `BANKING_RAIL_CALENDAR_READ` and `BANKING_RAIL_CALENDAR_MANAGE` to a principal whose role belongs to another tenant than the request's (observed against the real service; row level security still hid the rows). Asked with the tenant it denies. With no tenant nothing is invented: the check still fails closed. Tests: `internal/authz/client_test.go`; the TR-15b4 handler tests' stand-in now refuses a tenantless approval as the real service does.
