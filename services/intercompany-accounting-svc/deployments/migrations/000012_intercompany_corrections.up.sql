-- Migration: 000012_intercompany_corrections.up.sql
--
-- TR-05d2 (CTO directive ZS-FIN-CTO-003 Q10, SPEC_DEVIATIONS B17): a paired
-- intercompany correction. A posted intercompany pair (e.g. a treasury
-- transfer that the bank later returned, in whole or in part) is corrected by
-- an immutable correction linked to the original pair, never by editing the
-- pair. Each entity books its own correction journal in general-ledger-svc
-- (TR-05d1's linked correction); this service records which journal corrects
-- which leg, and how much of the pair's principal is corrected.
--
-- Directive acceptance, and where each part is enforced here:
--   * "Correction <= uncorrected principal (not merely current open match
--     balance)": the cumulative principal of all corrections of a pair never
--     exceeds the pair's amount (and the counterparty principal never its
--     counterparty_amount), whatever the pair's match status.
--   * "serialize by original pair": the insert trigger locks the pair row
--     FOR UPDATE before it sums, so two concurrent corrections queue.
--   * "allow formerly matched/closed entries to be superseded ... without
--     changing history": nothing here updates the pair; both tables are
--     append-only.
--   * "Partial success stays incomplete": a correction is COMPLETE only when
--     both legs are recorded. The status is derived from the legs, never a
--     column someone could update.
--
-- Corrections and legs are append-only (reject_immutable_row, migration
-- 000006), ENABLE + FORCE row level security, and carry tenant_id on every
-- row. The trigger functions filter by NEW.tenant_id explicitly, so they hold
-- even for a connection that bypasses RLS.

CREATE TABLE intercompany_corrections (
    correction_id              UUID          PRIMARY KEY,
    tenant_id                  VARCHAR(255)  NOT NULL,
    intercompany_entry_id      UUID          NOT NULL REFERENCES intercompany_entries (intercompany_entry_id),
    -- The caller's identity for this correction, e.g. treasury-return:<id>.
    -- Unique per tenant: the same ref is a replay, never a second correction.
    correction_ref             VARCHAR(255)  NOT NULL CHECK (btrim(correction_ref) <> ''),
    principal                  NUMERIC(18,4) NOT NULL CHECK (principal > 0),
    currency_code              VARCHAR(10)   NOT NULL,
    counterparty_principal     NUMERIC(18,4) NOT NULL CHECK (counterparty_principal > 0),
    counterparty_currency_code VARCHAR(10)   NOT NULL,
    reason                     TEXT          NOT NULL CHECK (btrim(reason) <> ''),
    evidence_ref               VARCHAR(512)  NOT NULL CHECK (btrim(evidence_ref) <> ''),
    created_by_principal_id    VARCHAR(255)  NOT NULL CHECK (btrim(created_by_principal_id) <> ''),
    correlation_id             VARCHAR(255),
    created_at                 TIMESTAMPTZ   NOT NULL DEFAULT now(),
    CONSTRAINT uq_intercompany_corrections_ref UNIQUE (tenant_id, correction_ref)
);

CREATE INDEX idx_intercompany_corrections_entry
    ON intercompany_corrections (tenant_id, intercompany_entry_id);

CREATE TABLE intercompany_correction_legs (
    correction_id            UUID          NOT NULL REFERENCES intercompany_corrections (correction_id),
    leg                      VARCHAR(10)   NOT NULL CHECK (leg IN ('source', 'target')),
    tenant_id                VARCHAR(255)  NOT NULL,
    intercompany_entry_id    UUID          NOT NULL REFERENCES intercompany_entries (intercompany_entry_id),
    legal_entity_id          VARCHAR(255)  NOT NULL,
    original_journal_id      UUID          NOT NULL,
    correction_journal_id    UUID          NOT NULL,
    amount                   NUMERIC(18,4) NOT NULL CHECK (amount > 0),
    currency_code            VARCHAR(10)   NOT NULL,
    -- This leg's own evidence: one entity's bank evidence never stands in for
    -- the other's ("Do not manufacture recipient-bank cash entry from payer
    -- bank evidence").
    evidence_ref             VARCHAR(512)  NOT NULL CHECK (btrim(evidence_ref) <> ''),
    recorded_by_principal_id VARCHAR(255)  NOT NULL CHECK (btrim(recorded_by_principal_id) <> ''),
    correlation_id           VARCHAR(255),
    recorded_at              TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (correction_id, leg),
    CONSTRAINT chk_correction_leg_not_original CHECK (correction_journal_id <> original_journal_id),
    -- One general-ledger journal corrects at most one leg of one correction.
    CONSTRAINT uq_intercompany_correction_journal UNIQUE (tenant_id, correction_journal_id)
);

CREATE INDEX idx_intercompany_correction_legs_entry
    ON intercompany_correction_legs (tenant_id, intercompany_entry_id);

-- Guard 1: a correction matches its pair's currencies, and the pair's
-- cumulative corrected principal never exceeds its principal.
CREATE OR REPLACE FUNCTION intercompany_correction_guard()
RETURNS trigger AS $$
DECLARE
    p          intercompany_entries%ROWTYPE;
    v_sum      NUMERIC;
    v_cp_sum   NUMERIC;
BEGIN
    -- Serialise by original pair: every correction of this pair waits here.
    SELECT * INTO p FROM intercompany_entries
     WHERE intercompany_entry_id = NEW.intercompany_entry_id AND tenant_id = NEW.tenant_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'intercompany correction %: pair % not found in tenant', NEW.correction_id, NEW.intercompany_entry_id
            USING ERRCODE = 'P0001';
    END IF;
    IF NEW.currency_code <> p.currency_code OR NEW.counterparty_currency_code <> p.counterparty_currency_code THEN
        RAISE EXCEPTION 'intercompany correction %: currencies %/% differ from the pair''s %/%',
            NEW.correction_id, NEW.currency_code, NEW.counterparty_currency_code, p.currency_code, p.counterparty_currency_code;
    END IF;
    IF p.currency_code = p.counterparty_currency_code AND NEW.counterparty_principal <> NEW.principal THEN
        RAISE EXCEPTION 'intercompany correction %: a same-currency pair corrects the same principal on both sides', NEW.correction_id;
    END IF;
    -- A fresh statement after the lock: sees every correction committed
    -- before this one got the lock.
    SELECT COALESCE(sum(principal), 0), COALESCE(sum(counterparty_principal), 0) INTO v_sum, v_cp_sum
      FROM intercompany_corrections
     WHERE tenant_id = NEW.tenant_id AND intercompany_entry_id = NEW.intercompany_entry_id;
    IF v_sum + NEW.principal > p.amount OR v_cp_sum + NEW.counterparty_principal > p.counterparty_amount THEN
        RAISE EXCEPTION 'intercompany correction %: cumulative principal would exceed the pair''s uncorrected principal', NEW.correction_id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_intercompany_correction_guard
    BEFORE INSERT ON intercompany_corrections
    FOR EACH ROW EXECUTE FUNCTION intercompany_correction_guard();

-- Guard 2: a leg names its side of the pair exactly: the side's entity, the
-- side's original journal (the target side only once a target journal is
-- matched), the side's principal and currency.
CREATE OR REPLACE FUNCTION intercompany_correction_leg_guard()
RETURNS trigger AS $$
DECLARE
    p intercompany_entries%ROWTYPE;
    c intercompany_corrections%ROWTYPE;
BEGIN
    SELECT * INTO c FROM intercompany_corrections
     WHERE correction_id = NEW.correction_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'intercompany correction leg: correction % not found in tenant', NEW.correction_id;
    END IF;
    IF c.intercompany_entry_id <> NEW.intercompany_entry_id THEN
        RAISE EXCEPTION 'intercompany correction leg: correction % corrects pair %, not %',
            NEW.correction_id, c.intercompany_entry_id, NEW.intercompany_entry_id;
    END IF;
    SELECT * INTO p FROM intercompany_entries
     WHERE intercompany_entry_id = NEW.intercompany_entry_id AND tenant_id = NEW.tenant_id
     FOR UPDATE;
    IF NEW.leg = 'source' THEN
        IF NEW.legal_entity_id <> p.source_legal_entity_id OR NEW.original_journal_id <> p.source_journal_id
           OR NEW.amount <> c.principal OR NEW.currency_code <> c.currency_code THEN
            RAISE EXCEPTION 'intercompany correction leg %/source does not match the pair''s source side and principal', NEW.correction_id;
        END IF;
    ELSE
        IF p.target_journal_id IS NULL THEN
            RAISE EXCEPTION 'intercompany correction leg %/target: the pair has no target journal to correct', NEW.correction_id;
        END IF;
        IF NEW.legal_entity_id <> p.target_legal_entity_id OR NEW.original_journal_id <> p.target_journal_id
           OR NEW.amount <> c.counterparty_principal OR NEW.currency_code <> c.counterparty_currency_code THEN
            RAISE EXCEPTION 'intercompany correction leg %/target does not match the pair''s target side and counterparty principal', NEW.correction_id;
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_intercompany_correction_leg_guard
    BEFORE INSERT ON intercompany_correction_legs
    FOR EACH ROW EXECUTE FUNCTION intercompany_correction_leg_guard();

-- Guard 3: once a pair has a correction, the facts the correction was
-- measured against stay fixed: its amounts and currencies, and, once a target
-- leg is recorded, its target journal (a re-match of a MISMATCH pair could
-- otherwise move the pair to a journal the recorded leg does not correct).
CREATE OR REPLACE FUNCTION intercompany_entry_corrected_guard()
RETURNS trigger AS $$
BEGIN
    IF NEW.amount IS DISTINCT FROM OLD.amount
       OR NEW.counterparty_amount IS DISTINCT FROM OLD.counterparty_amount
       OR NEW.currency_code IS DISTINCT FROM OLD.currency_code
       OR NEW.counterparty_currency_code IS DISTINCT FROM OLD.counterparty_currency_code
       OR NEW.source_journal_id IS DISTINCT FROM OLD.source_journal_id
       OR NEW.source_legal_entity_id IS DISTINCT FROM OLD.source_legal_entity_id
       OR NEW.target_legal_entity_id IS DISTINCT FROM OLD.target_legal_entity_id THEN
        IF EXISTS (SELECT 1 FROM intercompany_corrections
                    WHERE tenant_id = OLD.tenant_id AND intercompany_entry_id = OLD.intercompany_entry_id) THEN
            RAISE EXCEPTION 'intercompany pair %: amounts, currencies, entities and source journal are fixed once it has a correction',
                OLD.intercompany_entry_id;
        END IF;
    END IF;
    IF NEW.target_journal_id IS DISTINCT FROM OLD.target_journal_id THEN
        IF EXISTS (SELECT 1 FROM intercompany_correction_legs
                    WHERE tenant_id = OLD.tenant_id AND intercompany_entry_id = OLD.intercompany_entry_id AND leg = 'target') THEN
            RAISE EXCEPTION 'intercompany pair %: target journal is fixed once a target correction leg is recorded',
                OLD.intercompany_entry_id;
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_intercompany_entry_corrected_guard
    BEFORE UPDATE ON intercompany_entries
    FOR EACH ROW EXECUTE FUNCTION intercompany_entry_corrected_guard();

CREATE TRIGGER trigger_intercompany_corrections_immutable
    BEFORE UPDATE OR DELETE ON intercompany_corrections
    FOR EACH ROW EXECUTE FUNCTION reject_immutable_row();

CREATE TRIGGER trigger_intercompany_correction_legs_immutable
    BEFORE UPDATE OR DELETE ON intercompany_correction_legs
    FOR EACH ROW EXECUTE FUNCTION reject_immutable_row();

ALTER TABLE intercompany_corrections ENABLE ROW LEVEL SECURITY;
ALTER TABLE intercompany_corrections FORCE ROW LEVEL SECURITY;
CREATE POLICY intercompany_corrections_tenant_isolation ON intercompany_corrections
    FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE intercompany_correction_legs ENABLE ROW LEVEL SECURITY;
ALTER TABLE intercompany_correction_legs FORCE ROW LEVEL SECURITY;
CREATE POLICY intercompany_correction_legs_tenant_isolation ON intercompany_correction_legs
    FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
