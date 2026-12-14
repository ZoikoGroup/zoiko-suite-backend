ALTER TABLE payroll_exceptions
    DROP COLUMN IF EXISTS assignee,
    DROP COLUMN IF EXISTS due_at,
    DROP COLUMN IF EXISTS evidence_ref;
