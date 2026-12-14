-- Triage metadata the Payroll Console needs (spec ZS-PP-PAY-021-R): who owns an
-- exception, by when, and the evidence behind its resolution. All nullable:
-- existing exceptions have none and the service must not invent them.
ALTER TABLE payroll_exceptions
    ADD COLUMN assignee     VARCHAR(255),
    ADD COLUMN due_at       TIMESTAMP WITH TIME ZONE,
    ADD COLUMN evidence_ref TEXT;
