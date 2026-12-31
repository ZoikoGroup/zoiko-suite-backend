-- Q10: versioned voting policy, entitlement snapshot and verified identity binding. Additive only.
--
-- Why: the roster frozen at open-voting was one principal id per voter and one vote per principal. That is not a
-- legal voting rule. A board seat, a share class holding and a proxy are different legal capacities; one human may
-- hold several, and neither a share count alone nor an identity alone establishes eligibility. This migration adds:
--
--   board_voting_policies                 versioned policy DATA supplied by the company secretary / counsel
--                                         (quorum, threshold, rounding, tie rule, conflicts ...). Nothing here is a
--                                         default legal rule; a policy only means what its approved rules say.
--   board_identity_bindings               canonical party -> verified human principal / authorized representative,
--                                         with validity window, provenance and independent verification.
--   board_resolution_entitlement_snapshots / board_resolution_entitlements
--                                         the frozen eligible population (record date, seat or holding + class,
--                                         exact rational weight, rights, restrictions, exclusions, source register
--                                         version). Each entitlement has its own id, separate from the party id.
--   board_resolution_proxy_delegations    who may cast an entitlement on behalf of its holder.
--   board_resolution_entitlement_conflicts  conflicts, preserved.
--   board_resolution_ballots              one accepted ballot per entitlement per voting round (not per user).
--   board_resolution_ballot_rejections    late / invalid ballots, preserved and never counted.
--   board_resolution_voting_restarts      controlled restart after a material change.
--   board_resolution_certifications       the authoritative tally and the independent certifier.
--   board_resolution_external_adoptions   paper / minuted decisions adopted outside this service.
--
-- Weights are exact integers (NUMERIC(40,0) numerator over denominator); there are no floats anywhere.
BEGIN;

-- ---------------------------------------------------------------- voting policies
CREATE TABLE IF NOT EXISTS board_voting_policies (
    policy_id             UUID        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    legal_entity_id       TEXT        NOT NULL,
    policy_key            TEXT        NOT NULL,
    version               INTEGER     NOT NULL,
    decision_type         TEXT        NOT NULL,
    jurisdiction          TEXT        NOT NULL,
    instrument_ref        TEXT        NOT NULL,
    instrument_version    TEXT        NOT NULL,
    effective_from        DATE        NOT NULL,
    effective_to          DATE,
    rules                 JSONB       NOT NULL,
    content_hash          TEXT        NOT NULL,
    status                TEXT        NOT NULL DEFAULT 'DRAFT',
    authored_by           TEXT        NOT NULL,
    authored_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by           TEXT,
    approval_evidence_ref TEXT,
    approved_at           TIMESTAMPTZ,
    retired_by            TEXT,
    retired_at            TIMESTAMPTZ,
    retirement_reason     TEXT,
    row_version           BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (policy_id, tenant_id),
    CONSTRAINT uq_voting_policy_version UNIQUE (tenant_id, legal_entity_id, policy_key, version),
    CONSTRAINT ck_voting_policy_status CHECK (status IN ('DRAFT','APPROVED','RETIRED')),
    CONSTRAINT ck_voting_policy_decision_type
        CHECK (decision_type IN ('BOARD','COMMITTEE','SHAREHOLDER_CLASS','GENERAL_MEETING','WRITTEN_RESOLUTION')),
    CONSTRAINT ck_voting_policy_window CHECK (effective_to IS NULL OR effective_to >= effective_from),
    CONSTRAINT ck_voting_policy_version_positive CHECK (version >= 1 AND row_version >= 1),
    CONSTRAINT ck_voting_policy_maker_checker CHECK (approved_by IS NULL OR approved_by <> authored_by),
    CONSTRAINT ck_voting_policy_approved_has_evidence
        CHECK (status = 'DRAFT' OR (approved_by IS NOT NULL AND btrim(coalesce(approval_evidence_ref,'')) <> '' AND approved_at IS NOT NULL)),
    CONSTRAINT ck_voting_policy_retired_has_reason
        CHECK (status <> 'RETIRED' OR (retired_by IS NOT NULL AND retired_at IS NOT NULL AND btrim(coalesce(retirement_reason,'')) <> ''))
);
CREATE INDEX IF NOT EXISTS idx_voting_policies_entity ON board_voting_policies (tenant_id, legal_entity_id, status);

-- The rules of a policy never change once written (a new version is a new row); only the approval / retirement
-- fields move, forward only: DRAFT -> APPROVED -> RETIRED. DELETE is refused.
CREATE OR REPLACE FUNCTION board_voting_policy_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'board_voting_policies rows are never deleted';
    END IF;
    IF NEW.policy_id IS DISTINCT FROM OLD.policy_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.policy_key IS DISTINCT FROM OLD.policy_key
       OR NEW.version IS DISTINCT FROM OLD.version OR NEW.decision_type IS DISTINCT FROM OLD.decision_type
       OR NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction OR NEW.instrument_ref IS DISTINCT FROM OLD.instrument_ref
       OR NEW.instrument_version IS DISTINCT FROM OLD.instrument_version
       OR NEW.effective_from IS DISTINCT FROM OLD.effective_from OR NEW.effective_to IS DISTINCT FROM OLD.effective_to
       OR NEW.rules IS DISTINCT FROM OLD.rules OR NEW.content_hash IS DISTINCT FROM OLD.content_hash
       OR NEW.authored_by IS DISTINCT FROM OLD.authored_by OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'the content of a voting policy is immutable; create a new version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('DRAFT','APPROVED'))
         OR (OLD.status = 'APPROVED' AND NEW.status IN ('APPROVED','RETIRED'))
         OR (OLD.status = 'RETIRED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'invalid voting policy status transition % -> %', OLD.status, NEW.status;
    END IF;
    IF OLD.status <> 'DRAFT' AND (NEW.approved_by IS DISTINCT FROM OLD.approved_by
       OR NEW.approval_evidence_ref IS DISTINCT FROM OLD.approval_evidence_ref
       OR NEW.approved_at IS DISTINCT FROM OLD.approved_at) THEN
        RAISE EXCEPTION 'the approval of a voting policy is immutable';
    END IF;
    IF OLD.status = 'RETIRED' AND (NEW.retired_by IS DISTINCT FROM OLD.retired_by
       OR NEW.retired_at IS DISTINCT FROM OLD.retired_at OR NEW.retirement_reason IS DISTINCT FROM OLD.retirement_reason) THEN
        RAISE EXCEPTION 'the retirement of a voting policy is immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_board_voting_policies_guard ON board_voting_policies;
CREATE TRIGGER trg_board_voting_policies_guard BEFORE UPDATE OR DELETE ON board_voting_policies
    FOR EACH ROW EXECUTE FUNCTION board_voting_policy_guard();
-- Its own row_version bump (not board_bump_row_version from 000007), so 000007 can still be rolled back on its own.
CREATE OR REPLACE FUNCTION board_voting_bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_board_voting_policies_row_version ON board_voting_policies;
CREATE TRIGGER trg_board_voting_policies_row_version BEFORE UPDATE ON board_voting_policies
    FOR EACH ROW EXECUTE FUNCTION board_voting_bump_row_version();

-- ---------------------------------------------------------------- identity bindings
CREATE TABLE IF NOT EXISTS board_identity_bindings (
    binding_id                UUID        NOT NULL,
    tenant_id                 TEXT        NOT NULL,
    legal_entity_id           TEXT        NOT NULL,
    party_id                  TEXT        NOT NULL,
    principal_id              TEXT        NOT NULL,
    binding_kind              TEXT        NOT NULL,
    authority_evidence_ref    TEXT,
    valid_from                TIMESTAMPTZ NOT NULL,
    valid_to                  TIMESTAMPTZ,
    provenance                TEXT        NOT NULL,
    recorded_by               TEXT        NOT NULL,
    recorded_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    verification_status       TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    verified_by               TEXT,
    verified_at               TIMESTAMPTZ,
    verification_evidence_ref TEXT,
    revoked_by                TEXT,
    revoked_at                TIMESTAMPTZ,
    revocation_effective_at   TIMESTAMPTZ,
    revocation_reason         TEXT,
    row_version               BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (binding_id, tenant_id),
    CONSTRAINT ck_binding_kind CHECK (binding_kind IN ('PRINCIPAL','REPRESENTATIVE')),
    CONSTRAINT ck_binding_representative_has_authority
        CHECK (binding_kind <> 'REPRESENTATIVE' OR btrim(coalesce(authority_evidence_ref,'')) <> ''),
    CONSTRAINT ck_binding_window CHECK (valid_to IS NULL OR valid_to > valid_from),
    CONSTRAINT ck_binding_status CHECK (verification_status IN ('UNVERIFIED','VERIFIED')),
    CONSTRAINT ck_binding_provenance CHECK (btrim(provenance) <> ''),
    CONSTRAINT ck_binding_verified_has_evidence
        CHECK (verification_status = 'UNVERIFIED' OR
               (verified_by IS NOT NULL AND verified_at IS NOT NULL AND btrim(coalesce(verification_evidence_ref,'')) <> '')),
    -- maker-checker: the verifier is neither the person who recorded the mapping nor the principal it binds.
    CONSTRAINT ck_binding_independent_verifier
        CHECK (verified_by IS NULL OR (verified_by <> recorded_by AND verified_by <> principal_id)),
    CONSTRAINT ck_binding_revocation_complete
        CHECK ((revoked_at IS NULL AND revoked_by IS NULL AND revocation_effective_at IS NULL)
            OR (revoked_at IS NOT NULL AND revoked_by IS NOT NULL AND revocation_effective_at IS NOT NULL
                AND btrim(coalesce(revocation_reason,'')) <> ''))
);
CREATE INDEX IF NOT EXISTS idx_bindings_party ON board_identity_bindings (tenant_id, legal_entity_id, party_id);
CREATE INDEX IF NOT EXISTS idx_bindings_principal ON board_identity_bindings (tenant_id, principal_id);

CREATE OR REPLACE FUNCTION board_identity_binding_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'board_identity_bindings rows are never deleted';
    END IF;
    IF NEW.binding_id IS DISTINCT FROM OLD.binding_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.party_id IS DISTINCT FROM OLD.party_id
       OR NEW.principal_id IS DISTINCT FROM OLD.principal_id OR NEW.binding_kind IS DISTINCT FROM OLD.binding_kind
       OR NEW.authority_evidence_ref IS DISTINCT FROM OLD.authority_evidence_ref
       OR NEW.valid_from IS DISTINCT FROM OLD.valid_from OR NEW.valid_to IS DISTINCT FROM OLD.valid_to
       OR NEW.provenance IS DISTINCT FROM OLD.provenance OR NEW.recorded_by IS DISTINCT FROM OLD.recorded_by
       OR NEW.recorded_at IS DISTINCT FROM OLD.recorded_at THEN
        RAISE EXCEPTION 'an identity binding is immutable once recorded; revoke it and record a new one';
    END IF;
    IF OLD.verification_status = 'VERIFIED' AND (NEW.verification_status IS DISTINCT FROM OLD.verification_status
       OR NEW.verified_by IS DISTINCT FROM OLD.verified_by OR NEW.verified_at IS DISTINCT FROM OLD.verified_at
       OR NEW.verification_evidence_ref IS DISTINCT FROM OLD.verification_evidence_ref) THEN
        RAISE EXCEPTION 'the verification of an identity binding is immutable';
    END IF;
    IF OLD.revoked_at IS NOT NULL AND (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at OR NEW.revoked_by IS DISTINCT FROM OLD.revoked_by
       OR NEW.revocation_effective_at IS DISTINCT FROM OLD.revocation_effective_at
       OR NEW.revocation_reason IS DISTINCT FROM OLD.revocation_reason) THEN
        RAISE EXCEPTION 'the revocation of an identity binding is immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_board_identity_bindings_guard ON board_identity_bindings;
CREATE TRIGGER trg_board_identity_bindings_guard BEFORE UPDATE OR DELETE ON board_identity_bindings
    FOR EACH ROW EXECUTE FUNCTION board_identity_binding_guard();
DROP TRIGGER IF EXISTS trg_board_identity_bindings_row_version ON board_identity_bindings;
CREATE TRIGGER trg_board_identity_bindings_row_version BEFORE UPDATE ON board_identity_bindings
    FOR EACH ROW EXECUTE FUNCTION board_voting_bump_row_version();

-- ---------------------------------------------------------------- entitlement snapshots
CREATE TABLE IF NOT EXISTS board_resolution_entitlement_snapshots (
    snapshot_id             UUID        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    resolution_id           TEXT        NOT NULL,
    legal_entity_id         TEXT        NOT NULL,
    policy_id               UUID,
    record_date             DATE        NOT NULL,
    source_register_version TEXT        NOT NULL,
    source_register_ref     TEXT,
    roster_snapshot_id      UUID,
    register_basis          TEXT        NOT NULL,
    entitlement_hash        TEXT        NOT NULL,
    created_by              TEXT        NOT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (snapshot_id, tenant_id),
    CONSTRAINT ck_entitlement_snapshot_basis CHECK (register_basis IN ('REGISTER_REFERENCED','ASSERTED')),
    CONSTRAINT ck_entitlement_snapshot_version CHECK (btrim(source_register_version) <> ''),
    CONSTRAINT ck_entitlement_snapshot_ref CHECK (register_basis <> 'REGISTER_REFERENCED' OR roster_snapshot_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS idx_entitlement_snapshots_res ON board_resolution_entitlement_snapshots (tenant_id, resolution_id, created_at);

CREATE TABLE IF NOT EXISTS board_resolution_entitlements (
    entitlement_id   UUID          NOT NULL,
    snapshot_id      UUID          NOT NULL,
    tenant_id        TEXT          NOT NULL,
    resolution_id    TEXT          NOT NULL,
    party_id         TEXT          NOT NULL,
    joint_party_ids  TEXT[]        NOT NULL DEFAULT '{}',
    capacity_kind    TEXT          NOT NULL,
    seat_id          TEXT,
    holding_id       TEXT,
    share_class_id   TEXT,
    voting_rights    TEXT          NOT NULL,
    weight_num       NUMERIC(40,0) NOT NULL,
    weight_den       NUMERIC(40,0) NOT NULL DEFAULT 1,
    restrictions     JSONB         NOT NULL DEFAULT '[]'::jsonb,
    excluded         BOOLEAN       NOT NULL DEFAULT false,
    exclusion_reason TEXT,
    PRIMARY KEY (entitlement_id, tenant_id),
    CONSTRAINT ck_entitlement_capacity CHECK (capacity_kind IN ('SEAT','HOLDING')),
    CONSTRAINT ck_entitlement_seat_has_seat CHECK (capacity_kind <> 'SEAT' OR (seat_id IS NOT NULL AND holding_id IS NULL)),
    CONSTRAINT ck_entitlement_holding_has_holding
        CHECK (capacity_kind <> 'HOLDING' OR (holding_id IS NOT NULL AND share_class_id IS NOT NULL AND seat_id IS NULL)),
    CONSTRAINT ck_entitlement_rights CHECK (voting_rights IN ('VOTING','NON_VOTING')),
    CONSTRAINT ck_entitlement_weight CHECK (weight_num >= 0 AND weight_den >= 1),
    CONSTRAINT ck_entitlement_exclusion_reason CHECK (NOT excluded OR btrim(coalesce(exclusion_reason,'')) <> '')
);
CREATE INDEX IF NOT EXISTS idx_entitlements_snapshot ON board_resolution_entitlements (tenant_id, snapshot_id);

-- ---------------------------------------------------------------- proxy delegations
CREATE TABLE IF NOT EXISTS board_resolution_proxy_delegations (
    delegation_id           UUID        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    resolution_id           TEXT        NOT NULL,
    entitlement_id          UUID        NOT NULL,
    proxy_party_id          TEXT        NOT NULL,
    instruction             TEXT,
    instrument_evidence_ref TEXT        NOT NULL,
    valid_from              TIMESTAMPTZ NOT NULL,
    valid_to                TIMESTAMPTZ,
    recorded_by             TEXT        NOT NULL,
    recorded_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    verified_by             TEXT,
    verified_at             TIMESTAMPTZ,
    PRIMARY KEY (delegation_id, tenant_id),
    CONSTRAINT ck_proxy_instruction CHECK (instruction IS NULL OR instruction IN ('FOR','AGAINST','ABSTAIN')),
    CONSTRAINT ck_proxy_evidence CHECK (btrim(instrument_evidence_ref) <> ''),
    CONSTRAINT ck_proxy_window CHECK (valid_to IS NULL OR valid_to > valid_from),
    CONSTRAINT ck_proxy_independent_verifier CHECK (verified_by IS NULL OR verified_by <> recorded_by)
);
CREATE INDEX IF NOT EXISTS idx_proxy_res ON board_resolution_proxy_delegations (tenant_id, resolution_id, entitlement_id);

CREATE OR REPLACE FUNCTION board_proxy_delegation_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'board_resolution_proxy_delegations rows are never deleted';
    END IF;
    IF NEW.delegation_id IS DISTINCT FROM OLD.delegation_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.resolution_id IS DISTINCT FROM OLD.resolution_id OR NEW.entitlement_id IS DISTINCT FROM OLD.entitlement_id
       OR NEW.proxy_party_id IS DISTINCT FROM OLD.proxy_party_id OR NEW.instruction IS DISTINCT FROM OLD.instruction
       OR NEW.instrument_evidence_ref IS DISTINCT FROM OLD.instrument_evidence_ref
       OR NEW.valid_from IS DISTINCT FROM OLD.valid_from OR NEW.valid_to IS DISTINCT FROM OLD.valid_to
       OR NEW.recorded_by IS DISTINCT FROM OLD.recorded_by OR NEW.recorded_at IS DISTINCT FROM OLD.recorded_at THEN
        RAISE EXCEPTION 'a proxy delegation is immutable once recorded';
    END IF;
    IF OLD.verified_by IS NOT NULL AND (NEW.verified_by IS DISTINCT FROM OLD.verified_by OR NEW.verified_at IS DISTINCT FROM OLD.verified_at) THEN
        RAISE EXCEPTION 'the verification of a proxy delegation is immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_board_proxy_delegations_guard ON board_resolution_proxy_delegations;
CREATE TRIGGER trg_board_proxy_delegations_guard BEFORE UPDATE OR DELETE ON board_resolution_proxy_delegations
    FOR EACH ROW EXECUTE FUNCTION board_proxy_delegation_guard();

-- ---------------------------------------------------------------- conflicts, ballots, rejections, restarts, certifications
CREATE TABLE IF NOT EXISTS board_resolution_entitlement_conflicts (
    conflict_id     UUID        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    resolution_id   TEXT        NOT NULL,
    entitlement_id  UUID        NOT NULL,
    nature          TEXT        NOT NULL,
    evidence_ref    TEXT,
    self_declared   BOOLEAN     NOT NULL,
    declared_by     TEXT        NOT NULL,
    declared_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (conflict_id, tenant_id),
    CONSTRAINT ck_ent_conflict_nature CHECK (btrim(nature) <> ''),
    CONSTRAINT ck_ent_conflict_third_party_evidence CHECK (self_declared OR btrim(coalesce(evidence_ref,'')) <> '')
);
CREATE INDEX IF NOT EXISTS idx_ent_conflicts_res ON board_resolution_entitlement_conflicts (tenant_id, resolution_id, entitlement_id);

CREATE TABLE IF NOT EXISTS board_resolution_ballots (
    ballot_id            UUID        NOT NULL,
    tenant_id            TEXT        NOT NULL,
    resolution_id        TEXT        NOT NULL,
    voting_round         INTEGER     NOT NULL,
    entitlement_id       UUID        NOT NULL,
    vote                 TEXT        NOT NULL,
    cast_by              TEXT        NOT NULL,
    cast_party_id        TEXT        NOT NULL,
    binding_id           UUID        NOT NULL,
    capacity_basis       TEXT        NOT NULL,
    proxy_delegation_id  UUID,
    policy_id            UUID        NOT NULL,
    text_digest          TEXT        NOT NULL,
    cast_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ballot_id, tenant_id),
    -- One accepted ballot per ENTITLEMENT per voting round, whoever casts it (not one per user).
    CONSTRAINT uq_ballot_per_entitlement UNIQUE (tenant_id, resolution_id, voting_round, entitlement_id),
    CONSTRAINT ck_ballot_vote CHECK (vote IN ('FOR','AGAINST','ABSTAIN')),
    CONSTRAINT ck_ballot_basis CHECK (capacity_basis IN ('DIRECT','REPRESENTATIVE','PROXY')),
    CONSTRAINT ck_ballot_proxy_has_delegation CHECK (capacity_basis <> 'PROXY' OR proxy_delegation_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS idx_ballots_res ON board_resolution_ballots (tenant_id, resolution_id, voting_round);

CREATE TABLE IF NOT EXISTS board_resolution_ballot_rejections (
    rejection_id    UUID        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    resolution_id   TEXT        NOT NULL,
    voting_round    INTEGER     NOT NULL,
    entitlement_id  UUID,
    vote            TEXT,
    attempted_by    TEXT        NOT NULL,
    rejection_code  TEXT        NOT NULL,
    detail          TEXT,
    attempted_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (rejection_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_ballot_rejections_res ON board_resolution_ballot_rejections (tenant_id, resolution_id);

CREATE TABLE IF NOT EXISTS board_resolution_voting_restarts (
    restart_id            UUID        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    resolution_id         TEXT        NOT NULL,
    from_round            INTEGER     NOT NULL,
    reason                TEXT        NOT NULL,
    restarted_by          TEXT        NOT NULL,
    restarted_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    ballots_invalidated   INTEGER     NOT NULL,
    prior_policy_id       UUID,
    prior_snapshot_id     UUID,
    prior_text_digest     TEXT,
    PRIMARY KEY (restart_id, tenant_id),
    CONSTRAINT ck_restart_reason CHECK (btrim(reason) <> '')
);

CREATE TABLE IF NOT EXISTS board_resolution_certifications (
    certification_id UUID        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    resolution_id    TEXT        NOT NULL,
    voting_round     INTEGER     NOT NULL,
    outcome          TEXT        NOT NULL,
    policy_id        UUID        NOT NULL,
    policy_hash      TEXT        NOT NULL,
    snapshot_id      UUID        NOT NULL,
    entitlement_hash TEXT        NOT NULL,
    text_digest      TEXT        NOT NULL,
    ledger_hash      TEXT        NOT NULL,
    tally            JSONB       NOT NULL,
    tally_hash       TEXT        NOT NULL,
    opened_by        TEXT        NOT NULL,
    certified_by     TEXT        NOT NULL,
    certified_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (certification_id, tenant_id),
    CONSTRAINT uq_certification_round UNIQUE (tenant_id, resolution_id, voting_round),
    CONSTRAINT ck_certification_outcome CHECK (outcome IN ('PASSED','FAILED')),
    CONSTRAINT ck_certification_independent CHECK (certified_by <> opened_by)
);

CREATE TABLE IF NOT EXISTS board_resolution_external_adoptions (
    resolution_id             TEXT        NOT NULL,
    tenant_id                 TEXT        NOT NULL,
    adoption_method           TEXT        NOT NULL,
    adopted_on                DATE        NOT NULL,
    evidence_vault_id         TEXT        NOT NULL,
    evidence_digest           TEXT,
    statement                 TEXT        NOT NULL,
    text_digest               TEXT        NOT NULL,
    recorded_by               TEXT        NOT NULL,
    recorded_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    verified_by               TEXT,
    verified_at               TIMESTAMPTZ,
    verification_evidence_ref TEXT,
    PRIMARY KEY (resolution_id, tenant_id),
    CONSTRAINT ck_external_method CHECK (adoption_method IN ('MINUTED_MEETING','PAPER_WRITTEN_RESOLUTION','OTHER_EXTERNAL')),
    CONSTRAINT ck_external_evidence CHECK (btrim(evidence_vault_id) <> '' AND btrim(statement) <> ''),
    CONSTRAINT ck_external_independent_verifier CHECK (verified_by IS NULL OR verified_by <> recorded_by),
    CONSTRAINT ck_external_verified_complete
        CHECK ((verified_by IS NULL AND verified_at IS NULL) OR (verified_by IS NOT NULL AND verified_at IS NOT NULL))
);

CREATE OR REPLACE FUNCTION board_external_adoption_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'board_resolution_external_adoptions rows are never deleted';
    END IF;
    IF NEW.resolution_id IS DISTINCT FROM OLD.resolution_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.adoption_method IS DISTINCT FROM OLD.adoption_method OR NEW.adopted_on IS DISTINCT FROM OLD.adopted_on
       OR NEW.evidence_vault_id IS DISTINCT FROM OLD.evidence_vault_id OR NEW.evidence_digest IS DISTINCT FROM OLD.evidence_digest
       OR NEW.statement IS DISTINCT FROM OLD.statement OR NEW.text_digest IS DISTINCT FROM OLD.text_digest
       OR NEW.recorded_by IS DISTINCT FROM OLD.recorded_by OR NEW.recorded_at IS DISTINCT FROM OLD.recorded_at THEN
        RAISE EXCEPTION 'an external adoption record is immutable; only its independent verification may be added';
    END IF;
    IF OLD.verified_by IS NOT NULL THEN
        RAISE EXCEPTION 'the verification of an external adoption is immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_board_external_adoptions_guard ON board_resolution_external_adoptions;
CREATE TRIGGER trg_board_external_adoptions_guard BEFORE UPDATE OR DELETE ON board_resolution_external_adoptions
    FOR EACH ROW EXECUTE FUNCTION board_external_adoption_guard();

-- Append-only ledgers (board_resolution_append_only_guard() is created by migration 000006).
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['board_resolution_entitlement_snapshots','board_resolution_entitlements',
                             'board_resolution_entitlement_conflicts','board_resolution_ballots',
                             'board_resolution_ballot_rejections','board_resolution_voting_restarts',
                             'board_resolution_certifications'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION board_resolution_append_only_guard()', t, t);
    END LOOP;
END $$;

-- Forced tenant row-level security on every new table.
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['board_voting_policies','board_identity_bindings','board_resolution_entitlement_snapshots',
                             'board_resolution_entitlements','board_resolution_proxy_delegations',
                             'board_resolution_entitlement_conflicts','board_resolution_ballots',
                             'board_resolution_ballot_rejections','board_resolution_voting_restarts',
                             'board_resolution_certifications','board_resolution_external_adoptions'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format($p$CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true))$p$, t || '_tenant_isolation', t);
    END LOOP;
END $$;

-- ---------------------------------------------------------------- resolutions
ALTER TABLE board_resolutions
    ADD COLUMN IF NOT EXISTS voting_policy_id         UUID,
    ADD COLUMN IF NOT EXISTS entitlement_snapshot_id  UUID,
    ADD COLUMN IF NOT EXISTS voting_round             INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS voting_opened_by         TEXT,
    ADD COLUMN IF NOT EXISTS opened_content_digest    TEXT,
    ADD COLUMN IF NOT EXISTS opened_policy_hash       TEXT,
    ADD COLUMN IF NOT EXISTS opened_entitlement_hash  TEXT,
    ADD COLUMN IF NOT EXISTS adopted_external         BOOLEAN NOT NULL DEFAULT false;

-- ADOPTED_EXTERNAL: a paper / minuted decision adopted outside this service and independently verified. It is a
-- status distinct from PASSED (digitally voted).
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_status_known;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_status_known
    CHECK (status IN ('DRAFT','PROPOSED','OPEN','PASSED','FAILED','EXECUTED','SUPERSEDED','ARCHIVED','ADOPTED_EXTERNAL')) NOT VALID;

ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_open_has_quorum;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_open_has_quorum
    CHECK (status IN ('DRAFT','PROPOSED','ADOPTED_EXTERNAL') OR quorum_threshold IS NOT NULL OR voting_policy_id IS NOT NULL OR adopted_external) NOT VALID;

COMMIT;
