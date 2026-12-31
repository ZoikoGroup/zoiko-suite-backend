-- Q8 follow-ups on the quarantine reconciliation (000012): (1) the decider of a reconciliation (approve or reject) must also be
-- independent of the ORIGINAL decider of the closed case (resolved_by, resolved_subject, withdrawn_by) and of any principal
-- who recorded a successor decision on it; (2) an approval may not ignore or contradict a recorded successor decision: with a
-- successor present it must map to RESOLVED with the outcome of the latest successor. The service checks both first and
-- returns coded errors; this trigger is the backstop for any other writer. Only the trigger function is replaced.
BEGIN;

CREATE OR REPLACE FUNCTION obligation_dispute_qrec_guard() RETURNS trigger AS $$
DECLARE
    c        RECORD;
    deciders TEXT[];
    latest   RECORD;
    raisers  TEXT[];
    proposer TEXT[];
    decider  TEXT[];
    fixed    TEXT[] := ARRAY['status','decided_by','decided_subject','decided_at','decision_note','row_version'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'quarantine reconciliations are never deleted';
    END IF;
    SELECT d.status, d.raised_by, d.originator_subject, d.reconciliation_status, d.row_version, d.outcome_code,
           d.resolved_by, d.resolved_subject, d.withdrawn_by
      INTO c FROM obligation_disputes d WHERE d.tenant_id = NEW.tenant_id AND d.dispute_id = NEW.dispute_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'quarantine reconciliation needs an existing case';
    END IF;
    raisers := ARRAY(SELECT x FROM unnest(ARRAY[lower(btrim(c.raised_by)), lower(btrim(c.originator_subject))]) x WHERE x IS NOT NULL AND x <> '');

    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' THEN
            RAISE EXCEPTION 'a quarantine reconciliation starts as PROPOSED';
        END IF;
        IF c.status NOT IN ('RESOLVED','WITHDRAWN') OR c.reconciliation_status <> 'QUARANTINED'
           OR NOT EXISTS (SELECT 1 FROM obligation_dispute_quarantine q WHERE q.tenant_id = NEW.tenant_id AND q.dispute_id = NEW.dispute_id) THEN
            RAISE EXCEPTION 'only a quarantined case can be reconciled';
        END IF;
        IF NEW.case_status_at_proposal <> c.status OR NEW.case_outcome_at_proposal IS DISTINCT FROM c.outcome_code
           OR NEW.case_row_version_at_proposal <> c.row_version THEN
            RAISE EXCEPTION 'the proposal must state the quarantined case as it stands';
        END IF;
        proposer := ARRAY[lower(btrim(NEW.proposed_by)), lower(btrim(NEW.proposed_subject))];
        IF proposer && raisers THEN
            RAISE EXCEPTION 'the principal who raised the case may not propose its reconciliation';
        END IF;
        RETURN NEW;
    END IF;

    -- UPDATE: the one permitted change is the write-once decision of a pending proposal.
    IF OLD.status <> 'PROPOSED' THEN
        RAISE EXCEPTION 'a decided quarantine reconciliation cannot change';
    END IF;
    IF NEW.status NOT IN ('APPROVED','REJECTED') THEN
        RAISE EXCEPTION 'a pending quarantine reconciliation can only be approved or rejected';
    END IF;
    IF (to_jsonb(NEW) - fixed) <> (to_jsonb(OLD) - fixed) THEN
        RAISE EXCEPTION 'the facts of a quarantine reconciliation proposal cannot change';
    END IF;
    proposer := ARRAY[lower(btrim(OLD.proposed_by)), lower(btrim(OLD.proposed_subject))];
    decider  := ARRAY[lower(btrim(COALESCE(NEW.decided_by, ''))), lower(btrim(COALESCE(NEW.decided_subject, '')))];
    IF decider && proposer OR decider && raisers THEN
        RAISE EXCEPTION 'the adjudicator of a quarantine reconciliation must be independent of the proposer and of the principal who raised the case';
    END IF;
    -- 000014: independent also of whoever originally decided the closed case or recorded a successor decision on it.
    deciders := ARRAY(SELECT x FROM unnest(ARRAY[lower(btrim(COALESCE(c.resolved_by, ''))), lower(btrim(COALESCE(c.resolved_subject, ''))), lower(btrim(COALESCE(c.withdrawn_by, '')))]
                      || ARRAY(SELECT lower(btrim(adj)) FROM obligation_dispute_successors s, unnest(ARRAY[s.adjudicator_id, s.adjudicator_subject]) adj
                                WHERE s.tenant_id = NEW.tenant_id AND s.dispute_id = NEW.dispute_id)) x WHERE x <> '');
    IF decider && deciders THEN
        RAISE EXCEPTION 'the adjudicator of a quarantine reconciliation must be independent of the original decider of the closed case';
    END IF;
    -- 000014: a recorded successor decision is the current decision; an approval may only agree with it.
    IF NEW.status = 'APPROVED' THEN
        SELECT s.outcome_code INTO latest FROM obligation_dispute_successors s
         WHERE s.tenant_id = NEW.tenant_id AND s.dispute_id = NEW.dispute_id ORDER BY s.successor_version DESC LIMIT 1;
        IF FOUND AND NOT (NEW.target_state = 'RESOLVED' AND NEW.outcome_code = latest.outcome_code) THEN
            RAISE EXCEPTION 'the approved reconciliation conflicts with the successor decision recorded on the case';
        END IF;
    END IF;
    IF NEW.status = 'APPROVED' AND (c.status NOT IN ('RESOLVED','WITHDRAWN') OR c.reconciliation_status <> 'QUARANTINED') THEN
        RAISE EXCEPTION 'only a quarantined case can be reconciled';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMIT;
