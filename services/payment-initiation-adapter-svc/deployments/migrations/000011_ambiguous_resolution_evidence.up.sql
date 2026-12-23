-- PY-03 (payment-initiation-adapter A5): resolving an ambiguous (PENDING_UNKNOWN) attempt is an operator's
-- assertion of what the provider did. It now records what it rests on and who made it, and the database
-- refuses one without evidence, or one made by the principal who created the payment (BNK-07 SoD: "same
-- actor should not create payment and manually assert").
--
-- NOT VALID: rows resolved before this migration have no evidence and are left as they are (a resolved
-- attempt is terminal and can no longer be updated, see reject_attempt_mutation); every new resolution
-- is checked.

ALTER TABLE payment_initiation_attempts
    ADD COLUMN resolution_evidence_ref  TEXT NOT NULL DEFAULT '',
    ADD COLUMN resolved_by_principal_id TEXT NOT NULL DEFAULT '';

ALTER TABLE payment_initiation_attempts
    ADD CONSTRAINT payment_attempts_resolution_has_evidence
    CHECK (resolved_at IS NULL OR (btrim(resolution_evidence_ref) <> '' AND btrim(resolved_by_principal_id) <> '')) NOT VALID;

ALTER TABLE payment_initiation_attempts
    ADD CONSTRAINT payment_attempts_resolver_not_creator
    CHECK (resolved_by_principal_id = '' OR resolved_by_principal_id <> created_by_principal_id) NOT VALID;
