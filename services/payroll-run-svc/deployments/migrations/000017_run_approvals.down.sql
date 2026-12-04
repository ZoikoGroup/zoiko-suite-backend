-- Refuses to destroy signer evidence: roll back only while no receipt exists.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM payroll_run_approvals) THEN
        RAISE EXCEPTION 'payroll_run_approvals holds signer receipts; refusing to drop approval evidence';
    END IF;
END $$;

DROP TRIGGER IF EXISTS payroll_run_approval_guard ON payroll_run_approvals;
DROP FUNCTION IF EXISTS payroll_run_approval_guard();
DROP TABLE IF EXISTS payroll_run_approvals;
ALTER TABLE payroll_runs DROP CONSTRAINT IF EXISTS payroll_runs_calculation_hash_check;
ALTER TABLE payroll_runs
    DROP COLUMN IF EXISTS calculation_hash,
    DROP COLUMN IF EXISTS calculation_version,
    DROP COLUMN IF EXISTS initiated_by;
