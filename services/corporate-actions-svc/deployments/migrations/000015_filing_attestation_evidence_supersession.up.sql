-- CTO directive Q5 / Q6 (LEG-01 / LEG-02 / LEG-03): independent attestation of registry filings, and append-only
-- supersession of evidence links.
--
-- Everything here is additive and append-only. No row of register_evidence, share_register_filings or
-- ownership_snapshots is ever updated or deleted: the incorrect historical reference, its file and its digest stay
-- exactly as recorded, and a certified snapshot is untouched.

-- ---------------------------------------------------------------------------------------------------------------
-- Q5. Filing stages.
--
-- The stages are kept apart on purpose: preparation (prepared_by), authorization (the register change's own
-- approval), submission attempt (kind SUBMISSION), transport receipt (share_filing_transport_events, from an
-- authenticated registry callback, evidence only), acknowledgement review (share_filing_reviews, a second person),
-- acceptance / rejection (kind ACKNOWLEDGEMENT), registration and legal effectiveness (the register change's own
-- status). A registry callback never creates acceptance, and acceptance never changes when a change took effect.
-- ---------------------------------------------------------------------------------------------------------------
ALTER TABLE share_register_filings
    ADD COLUMN IF NOT EXISTS on_behalf_of        TEXT,         -- subject the recorder says they acted for (delegation); widens exclusion only
    ADD COLUMN IF NOT EXISTS prepared_by         TEXT,         -- who prepared the filing, when not the recorder
    ADD COLUMN IF NOT EXISTS form_code           TEXT,         -- from rule / pack data only, never defaulted here
    ADD COLUMN IF NOT EXISTS due_date            DATE,         -- from rule / pack data only, never computed here
    ADD COLUMN IF NOT EXISTS rule_pack_ref       TEXT,
    ADD COLUMN IF NOT EXISTS review_id           TEXT,
    ADD COLUMN IF NOT EXISTS reviewed_by         TEXT,
    ADD COLUMN IF NOT EXISTS authority_reference TEXT,
    ADD COLUMN IF NOT EXISTS received_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS document_hash       TEXT,
    ADD COLUMN IF NOT EXISTS source_artifact_ref TEXT;

ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_kind;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_outcome;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_pair;
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_kind CHECK (kind IN ('SUBMISSION', 'ACKNOWLEDGEMENT', 'RESOLUTION'));
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_outcome CHECK (outcome IN
    ('SUBMITTED', 'PENDING', 'ACCEPTED', 'REJECTED', 'NOT_RECEIVED'));
-- A RESOLUTION closes a PENDING (outcome unknown) submission as never received by the registry, so that it can be
-- filed again. It carries the reason; it is not an acceptance.
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_pair CHECK (
    (kind = 'SUBMISSION' AND outcome IN ('SUBMITTED', 'PENDING') AND answers_filing_id IS NULL) OR
    (kind = 'ACKNOWLEDGEMENT' AND outcome IN ('ACCEPTED', 'REJECTED') AND answers_filing_id IS NOT NULL
        AND COALESCE(registry_ref, '') <> '') OR
    (kind = 'RESOLUTION' AND outcome = 'NOT_RECEIVED' AND answers_filing_id IS NOT NULL AND COALESCE(reason, '') <> '')
);
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_rule_source;
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_rule_source CHECK (
    (form_code IS NULL AND due_date IS NULL) OR COALESCE(rule_pack_ref, '') <> '');
-- Acknowledgements recorded from now on carry the full manual-attestation record and a second-person review. Rows
-- recorded before this migration are not re-checked (NOT VALID).
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_ack_attested;
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_ack_attested CHECK (
    kind <> 'ACKNOWLEDGEMENT' OR (
        review_id IS NOT NULL AND reviewed_by IS NOT NULL AND lower(reviewed_by) <> lower(recorded_by)
        AND COALESCE(authority_reference, '') <> '' AND received_at IS NOT NULL
        AND COALESCE(document_hash, '') ~ '^[0-9a-f]{64}$' AND COALESCE(source_artifact_ref, '') <> ''
    )) NOT VALID;

-- Second-person review of an acknowledgement's source artifact. The reviewer has to be a different human from the
-- person who prepared / submitted the filing; the store checks this and so does the guard below.
CREATE TABLE IF NOT EXISTS share_filing_reviews (
    review_id           TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    legal_entity_id     TEXT        NOT NULL,
    filing_id           TEXT        NOT NULL,   -- the submission being answered
    subject_type        TEXT        NOT NULL,
    subject_id          TEXT        NOT NULL,
    submission_id       TEXT        NOT NULL,
    scope               TEXT        NOT NULL,
    authority_reference TEXT        NOT NULL,
    received_at         TIMESTAMPTZ NOT NULL,
    document_hash       TEXT        NOT NULL,
    source_artifact_ref TEXT        NOT NULL,
    document_check      TEXT        NOT NULL,
    reviewed_by         TEXT        NOT NULL,
    on_behalf_of        TEXT,
    recorded_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (review_id, tenant_id),
    CONSTRAINT fk_share_filing_review_filing FOREIGN KEY (filing_id, tenant_id) REFERENCES share_register_filings (filing_id, tenant_id),
    CONSTRAINT ck_share_filing_review_hash CHECK (document_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_share_filing_review_check CHECK (document_check = 'VERIFIED'),
    CONSTRAINT ck_share_filing_review_subject CHECK (subject_type IN ('SHARE_CLASS', 'SHARE_TRANSACTION')),
    CONSTRAINT ck_share_filing_review_submission CHECK (submission_id = filing_id)
);
CREATE INDEX IF NOT EXISTS idx_share_filing_reviews_filing ON share_filing_reviews (tenant_id, filing_id, recorded_at);

-- Transport evidence from an authenticated, signed registry callback. It is evidence that something reached or left
-- the registry; it is not an attestation, never creates an acknowledgement and never satisfies the second-person
-- review. reported_outcome is what the registry claims, kept as received and unverified.
CREATE TABLE IF NOT EXISTS share_filing_transport_events (
    transport_event_id TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    legal_entity_id    TEXT        NOT NULL,
    filing_id          TEXT        NOT NULL,
    callback_id        TEXT        NOT NULL,
    registry_ref       TEXT,
    transport_status   TEXT        NOT NULL,
    reported_outcome   TEXT,
    occurred_at        TIMESTAMPTZ NOT NULL,
    payload_digest     TEXT        NOT NULL,
    source_workload    TEXT        NOT NULL,
    correlation_id     TEXT,
    recorded_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (transport_event_id, tenant_id),
    CONSTRAINT fk_share_filing_transport_filing FOREIGN KEY (filing_id, tenant_id) REFERENCES share_register_filings (filing_id, tenant_id),
    CONSTRAINT uq_share_filing_transport_callback UNIQUE (tenant_id, filing_id, callback_id),
    CONSTRAINT ck_share_filing_transport_status CHECK (transport_status IN ('DELIVERED', 'RECEIVED', 'DELIVERY_FAILED', 'STATUS_REPORTED')),
    CONSTRAINT ck_share_filing_transport_digest CHECK (payload_digest ~ '^[0-9a-f]{64}$')
);
CREATE INDEX IF NOT EXISTS idx_share_filing_transport_filing ON share_filing_transport_events (tenant_id, filing_id, recorded_at);

-- An acknowledgement or resolution has to come from a different human than the one who recorded (or prepared, or
-- acted for) the submission it answers, and than its own reviewer. Compared on subject ids, never on roles.
CREATE OR REPLACE FUNCTION share_filing_independence_guard() RETURNS trigger AS $$
DECLARE
    sub share_register_filings%ROWTYPE;
    actors TEXT[];
    involved TEXT[];
BEGIN
    IF NEW.kind NOT IN ('ACKNOWLEDGEMENT', 'RESOLUTION') THEN
        RETURN NEW;
    END IF;
    SELECT * INTO sub FROM share_register_filings WHERE filing_id = NEW.answers_filing_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;
    actors := ARRAY[lower(NEW.recorded_by), lower(COALESCE(NEW.on_behalf_of, '')), lower(COALESCE(NEW.reviewed_by, ''))];
    involved := ARRAY[lower(sub.recorded_by), lower(COALESCE(sub.on_behalf_of, '')), lower(COALESCE(sub.prepared_by, ''))];
    IF EXISTS (SELECT 1 FROM unnest(actors) a JOIN unnest(involved) i ON a = i WHERE a <> '') THEN
        RAISE EXCEPTION 'independent_attestation_required: the person who prepared or submitted a filing cannot attest its answer'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_share_filing_independence ON share_register_filings;
CREATE TRIGGER trg_share_filing_independence BEFORE INSERT ON share_register_filings
    FOR EACH ROW EXECUTE FUNCTION share_filing_independence_guard();

-- ---------------------------------------------------------------------------------------------------------------
-- Q6. Evidence link supersession and restriction.
--
-- register_evidence rows are never edited. A link's current standing is derived from its state events:
--   ACTIVE (no state event) -> SUPERSEDED | DISPUTED | RESTRICTED, DISPUTED -> SUPERSEDED | RESTRICTED.
-- A supersession is proposed by one person and approved by a second; only the approval changes the link and creates
-- the successor reference. link_version counts the state events (starting at 1) and is what expected_version means
-- on these commands.
--
-- Coordination point with evidence-manifest-svc: this service does not call it. Approving a supersession and
-- restricting a link each emit an event (register_evidence.superseded / register_evidence.restricted) marked
-- manifest_rebuild_required. The consumer rebuilds readiness manifests as NEW versions; manifests already certified
-- are not touched here and the replacement does not revalidate past decisions or cure incomplete evidence.
-- ---------------------------------------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS register_evidence_link_events (
    link_event_id                  TEXT        NOT NULL,
    tenant_id                      TEXT        NOT NULL,
    legal_entity_id                TEXT        NOT NULL,
    evidence_id                    TEXT        NOT NULL,
    event_type                     TEXT        NOT NULL,
    proposal_id                    TEXT,
    disposition                    TEXT,
    resulting_status               TEXT,
    link_version_after             BIGINT      NOT NULL,
    successor_evidence_id          TEXT,
    successor_evidence_type        TEXT,
    successor_description          TEXT,
    successor_document_ref         TEXT,
    successor_digest_sha256        TEXT,
    successor_document_check       TEXT,
    successor_document_check_reason TEXT,
    effective_date                 DATE,
    reason                         TEXT        NOT NULL,
    source                         TEXT        NOT NULL,
    restriction_class              TEXT,
    correlation_id                 TEXT,
    actor_id                       TEXT        NOT NULL,
    on_behalf_of                   TEXT,
    recorded_at                    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (link_event_id, tenant_id),
    CONSTRAINT fk_link_event_evidence FOREIGN KEY (evidence_id, tenant_id) REFERENCES register_evidence (evidence_id, tenant_id),
    CONSTRAINT fk_link_event_successor FOREIGN KEY (successor_evidence_id, tenant_id) REFERENCES register_evidence (evidence_id, tenant_id),
    CONSTRAINT ck_link_event_type CHECK (event_type IN ('SUPERSESSION_PROPOSED', 'SUPERSESSION_APPROVED', 'RESTRICTED')),
    CONSTRAINT ck_link_event_disposition CHECK (disposition IS NULL OR disposition IN ('SUPERSEDED', 'DISPUTED')),
    CONSTRAINT ck_link_event_status CHECK (resulting_status IS NULL OR resulting_status IN ('SUPERSEDED', 'DISPUTED', 'RESTRICTED')),
    CONSTRAINT ck_link_event_version CHECK (link_version_after >= 1),
    CONSTRAINT ck_link_event_shape CHECK (
        (event_type = 'SUPERSESSION_PROPOSED' AND disposition IS NOT NULL AND resulting_status IS NULL AND proposal_id IS NULL
            AND effective_date IS NOT NULL
            AND (disposition = 'DISPUTED' OR (COALESCE(successor_document_ref, '') <> '' AND COALESCE(successor_digest_sha256, '') ~ '^[0-9a-f]{64}$'
                 AND successor_evidence_type IS NOT NULL))) OR
        (event_type = 'SUPERSESSION_APPROVED' AND proposal_id IS NOT NULL AND resulting_status IN ('SUPERSEDED', 'DISPUTED')
            AND effective_date IS NOT NULL AND (resulting_status = 'DISPUTED' OR successor_evidence_id IS NOT NULL)) OR
        (event_type = 'RESTRICTED' AND resulting_status = 'RESTRICTED' AND COALESCE(restriction_class, '') <> '')
    )
);
-- Each state event takes the next link_version, so two concurrent changes to one link cannot both commit.
CREATE UNIQUE INDEX IF NOT EXISTS uq_link_event_version
    ON register_evidence_link_events (tenant_id, evidence_id, link_version_after)
    WHERE event_type IN ('SUPERSESSION_APPROVED', 'RESTRICTED');
-- A proposal is decided once.
CREATE UNIQUE INDEX IF NOT EXISTS uq_link_event_proposal
    ON register_evidence_link_events (tenant_id, proposal_id) WHERE proposal_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_link_events_evidence ON register_evidence_link_events (tenant_id, evidence_id, recorded_at);

DROP TRIGGER IF EXISTS trg_register_evidence_link_events_guard ON register_evidence_link_events;
CREATE TRIGGER trg_register_evidence_link_events_guard BEFORE UPDATE OR DELETE ON register_evidence_link_events
    FOR EACH ROW EXECUTE FUNCTION register_evidence_filings_guard();
DROP TRIGGER IF EXISTS trg_share_filing_reviews_guard ON share_filing_reviews;
CREATE TRIGGER trg_share_filing_reviews_guard BEFORE UPDATE OR DELETE ON share_filing_reviews
    FOR EACH ROW EXECUTE FUNCTION register_evidence_filings_guard();
DROP TRIGGER IF EXISTS trg_share_filing_transport_guard ON share_filing_transport_events;
CREATE TRIGGER trg_share_filing_transport_guard BEFORE UPDATE OR DELETE ON share_filing_transport_events
    FOR EACH ROW EXECUTE FUNCTION register_evidence_filings_guard();

-- The approver of a supersession is a different human from its proposer.
CREATE OR REPLACE FUNCTION register_evidence_link_independence_guard() RETURNS trigger AS $$
DECLARE
    prop register_evidence_link_events%ROWTYPE;
BEGIN
    IF NEW.event_type <> 'SUPERSESSION_APPROVED' THEN
        RETURN NEW;
    END IF;
    SELECT * INTO prop FROM register_evidence_link_events
        WHERE link_event_id = NEW.proposal_id AND tenant_id = NEW.tenant_id AND event_type = 'SUPERSESSION_PROPOSED';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a supersession is approved against a proposal' USING ERRCODE = '23514';
    END IF;
    IF lower(NEW.actor_id) IN (lower(prop.actor_id), lower(COALESCE(prop.on_behalf_of, '')))
       OR (COALESCE(NEW.on_behalf_of, '') <> '' AND lower(NEW.on_behalf_of) IN (lower(prop.actor_id), lower(COALESCE(prop.on_behalf_of, '')))) THEN
        RAISE EXCEPTION 'independent_attestation_required: the proposer of a supersession cannot approve it' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_register_evidence_link_independence ON register_evidence_link_events;
CREATE TRIGGER trg_register_evidence_link_independence BEFORE INSERT ON register_evidence_link_events
    FOR EACH ROW EXECUTE FUNCTION register_evidence_link_independence_guard();

-- The normal read of an evidence link: its row plus its derived standing. RESTRICTED links are not selectable
-- through the normal-read queries (they filter link_status), so they drop out of reads, search and derivatives.
CREATE OR REPLACE VIEW register_evidence_links AS
SELECT e.evidence_id, e.tenant_id, e.legal_entity_id, e.subject_type, e.subject_id, e.evidence_type, e.description,
       e.document_ref, e.digest_sha256, e.document_check, e.document_check_reason, e.recorded_by, e.recorded_at,
       COALESCE(s.resulting_status, 'ACTIVE') AS link_status,
       COALESCE(s.link_version_after, 1)      AS link_version,
       s.successor_evidence_id                AS superseded_by_evidence_id
FROM register_evidence e
LEFT JOIN LATERAL (
    SELECT le.resulting_status, le.link_version_after, le.successor_evidence_id
    FROM register_evidence_link_events le
    WHERE le.tenant_id = e.tenant_id AND le.evidence_id = e.evidence_id
      AND le.event_type IN ('SUPERSESSION_APPROVED', 'RESTRICTED')
    ORDER BY le.link_version_after DESC LIMIT 1
) s ON TRUE;

ALTER TABLE share_filing_reviews ENABLE ROW LEVEL SECURITY;
ALTER TABLE share_filing_reviews FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS share_filing_reviews_tenant_isolation ON share_filing_reviews;
CREATE POLICY share_filing_reviews_tenant_isolation ON share_filing_reviews FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE share_filing_transport_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE share_filing_transport_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS share_filing_transport_events_tenant_isolation ON share_filing_transport_events;
CREATE POLICY share_filing_transport_events_tenant_isolation ON share_filing_transport_events FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE register_evidence_link_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE register_evidence_link_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS register_evidence_link_events_tenant_isolation ON register_evidence_link_events;
CREATE POLICY register_evidence_link_events_tenant_isolation ON register_evidence_link_events FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
