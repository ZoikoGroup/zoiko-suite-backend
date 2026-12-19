-- Migration 000012: an ambiguous attempt is resolved by two people (tracker PY-03, CTO directive ZS-FIN-CTO-002 P1;
-- payment-initiation-adapter SPEC_DEVIATIONS B19).
--
-- P1: "Independent resolver proposes submitted or confirmed-not-submitted using authenticated bank/provider evidence,
-- original attempt ID and provider payment ID where submitted; second authorized reviewer must differ from maker and
-- proposer ... If inconclusive retain unknown and escalate ... Only after confirmation publish status once via outbox."
--
-- A proposal is recorded here; the attempt changes only when a second person confirms it. A declined proposal is kept
-- (the attempt stays PENDING_UNKNOWN) and another may be proposed. send_count_at_proposal pins the proposal to the send
-- it judged: a send after it makes the proposal stale and it cannot be confirmed.
CREATE TABLE ambiguous_resolution_proposals (
    proposal_id              UUID         PRIMARY KEY,
    tenant_id                UUID         NULL,
    attempt_id               UUID         NOT NULL REFERENCES payment_initiation_attempts (attempt_id),
    proposed_status          VARCHAR(32)  NOT NULL,
    note                     TEXT         NOT NULL,
    evidence_ref             TEXT         NOT NULL,
    provider_ref             TEXT         NOT NULL DEFAULT '',
    payload_digest           CHAR(64)     NOT NULL,
    send_count_at_proposal   INTEGER      NOT NULL,
    proposed_by_principal_id TEXT         NOT NULL,
    proposed_at              TIMESTAMPTZ  NOT NULL DEFAULT now(),
    status                   VARCHAR(16)  NOT NULL DEFAULT 'PENDING_REVIEW',
    reviewed_by_principal_id TEXT         NOT NULL DEFAULT '',
    reviewed_at              TIMESTAMPTZ  NULL,
    review_note              TEXT         NOT NULL DEFAULT '',
    CONSTRAINT resolution_proposal_status_known CHECK (status IN ('PENDING_REVIEW', 'CONFIRMED', 'DECLINED')),
    CONSTRAINT resolution_proposal_outcome_known CHECK (proposed_status IN ('SUBMITTED', 'REJECTED_BEFORE_SUBMISSION')),
    CONSTRAINT resolution_proposal_has_evidence CHECK (
        btrim(note) <> '' AND btrim(evidence_ref) <> '' AND btrim(proposed_by_principal_id) <> ''
        AND (proposed_status <> 'SUBMITTED' OR btrim(provider_ref) <> '')),
    CONSTRAINT resolution_proposal_review_shape CHECK (
        (status = 'PENDING_REVIEW' AND reviewed_by_principal_id = '' AND reviewed_at IS NULL)
        OR (status <> 'PENDING_REVIEW' AND btrim(reviewed_by_principal_id) <> '' AND reviewed_at IS NOT NULL)),
    CONSTRAINT resolution_proposal_decline_has_reason CHECK (status <> 'DECLINED' OR btrim(review_note) <> ''),
    CONSTRAINT sod_resolution_reviewer_not_proposer CHECK (reviewed_by_principal_id = '' OR reviewed_by_principal_id <> proposed_by_principal_id)
);

-- One proposal under review per attempt, and at most one confirmed.
CREATE UNIQUE INDEX uq_resolution_proposal_one_pending ON ambiguous_resolution_proposals (attempt_id) WHERE status = 'PENDING_REVIEW';
CREATE UNIQUE INDEX uq_resolution_proposal_one_confirmed ON ambiguous_resolution_proposals (attempt_id) WHERE status = 'CONFIRMED';
CREATE INDEX idx_resolution_proposal_attempt ON ambiguous_resolution_proposals (tenant_id, attempt_id, proposed_at);

ALTER TABLE ambiguous_resolution_proposals ENABLE ROW LEVEL SECURITY;
ALTER TABLE ambiguous_resolution_proposals FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ambiguous_resolution_proposals
    USING (tenant_id IS NULL OR tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''));

-- Neither the proposer nor the reviewer may be the payment's creator (BNK-07: "same actor should not create payment and
-- manually assert"); the proposal's tenant is its attempt's; a decided proposal never changes, an undecided one changes
-- only by its decision; nothing is deleted.
CREATE OR REPLACE FUNCTION guard_resolution_proposal() RETURNS TRIGGER AS $$
DECLARE
    creator TEXT;
    attempt_tenant UUID;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ambiguous_resolution_proposals rows are never deleted';
    END IF;
    SELECT created_by_principal_id, tenant_id INTO creator, attempt_tenant
      FROM payment_initiation_attempts WHERE attempt_id = NEW.attempt_id;
    IF TG_OP = 'INSERT' THEN
        IF NEW.tenant_id IS DISTINCT FROM attempt_tenant THEN
            RAISE EXCEPTION 'a resolution proposal belongs to its attempt''s tenant';
        END IF;
        IF NEW.proposed_by_principal_id = creator THEN
            RAISE EXCEPTION 'the principal who created the payment cannot propose its outcome'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'sod_resolution_proposer_not_creator';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'PENDING_REVIEW' THEN
        RAISE EXCEPTION 'resolution proposal % is % and can no longer change', OLD.proposal_id, OLD.status;
    END IF;
    IF (NEW.proposal_id, NEW.tenant_id, NEW.attempt_id, NEW.proposed_status, NEW.note, NEW.evidence_ref, NEW.provider_ref,
        NEW.payload_digest, NEW.send_count_at_proposal, NEW.proposed_by_principal_id, NEW.proposed_at)
       IS DISTINCT FROM
       (OLD.proposal_id, OLD.tenant_id, OLD.attempt_id, OLD.proposed_status, OLD.note, OLD.evidence_ref, OLD.provider_ref,
        OLD.payload_digest, OLD.send_count_at_proposal, OLD.proposed_by_principal_id, OLD.proposed_at) THEN
        RAISE EXCEPTION 'a resolution proposal''s content never changes; only its review is recorded';
    END IF;
    IF NEW.reviewed_by_principal_id = creator THEN
        RAISE EXCEPTION 'the principal who created the payment cannot review its outcome'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'sod_resolution_reviewer_not_creator';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_resolution_proposal BEFORE INSERT OR UPDATE OR DELETE ON ambiguous_resolution_proposals
    FOR EACH ROW EXECUTE FUNCTION guard_resolution_proposal();

-- The attempt records which proposal resolved it and who confirmed it. Every new resolution needs both, and the
-- confirmer is neither the proposer (resolved_by_principal_id) nor the creator. NOT VALID: attempts resolved before
-- this migration by one person are terminal (reject_attempt_mutation) and keep their history.
ALTER TABLE payment_initiation_attempts
    ADD COLUMN resolution_proposal_id UUID NULL REFERENCES ambiguous_resolution_proposals (proposal_id),
    ADD COLUMN resolution_confirmed_by_principal_id TEXT NOT NULL DEFAULT '';

ALTER TABLE payment_initiation_attempts
    ADD CONSTRAINT payment_attempts_resolution_reviewed CHECK (
        resolved_at IS NULL
        OR (resolution_proposal_id IS NOT NULL
            AND btrim(resolution_confirmed_by_principal_id) <> ''
            AND resolution_confirmed_by_principal_id <> resolved_by_principal_id
            AND resolution_confirmed_by_principal_id <> created_by_principal_id)) NOT VALID;
