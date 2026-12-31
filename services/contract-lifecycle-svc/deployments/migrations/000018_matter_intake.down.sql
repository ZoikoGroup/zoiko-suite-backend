DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM legal_matters WHERE status = 'INTAKE') THEN
        RAISE EXCEPTION 'cannot drop the INTAKE matter state while matters are still at intake; accept or decline them first';
    END IF;
END $$;
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_status;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_status CHECK (status IN ('OPEN','ACTIVE','SETTLING','ON_HOLD','CLOSED','ARCHIVED'));
