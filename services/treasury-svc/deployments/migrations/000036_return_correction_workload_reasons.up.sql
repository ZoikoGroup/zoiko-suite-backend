-- Migration 000036: a return's correction can wait on treasury's workload identity (tracker TR-05d4c; CTO directive
-- ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B48).
--
-- Treasury now reaches general-ledger-svc and intercompany-accounting-svc as its own workload, with an envelope
-- identity-context issues per tenant. When that envelope cannot be had the correction is not forwarded under the
-- person's principal instead (no fail-open): the return stays CORRECTION_PENDING with one of two new reasons.
--   WORKLOAD_IDENTITY_REFUSED     identity-context refused (the tenant has not enrolled the workload, or its
--                                 registration does not allow the call): an operator fixes it, then it is run again.
--   WORKLOAD_IDENTITY_UNAVAILABLE identity-context did not answer, or the certificate is not issued yet: run it again.
-- Only the list of reasons changes; every other rule of 000035 stands.

ALTER TABLE treasury_transfer_returns
    DROP CONSTRAINT transfer_return_correction_pending,
    ADD CONSTRAINT transfer_return_correction_pending CHECK (
        (status = 'CORRECTION_PENDING') = (correction_pending_reason IS NOT NULL)
        AND (correction_pending_reason IS NULL OR correction_pending_reason IN (
            'BREAKDOWN_MISSING', 'FEE_BEARER_NOT_SUPPORTED', 'FEE_WITHOUT_JOURNAL', 'NO_ORIGINAL_JOURNAL',
            'ORIGINAL_UNRECOGNISED', 'PERIOD_CLOSED', 'PERIOD_UNAVAILABLE', 'MAPPING_MISSING', 'GL_REFUSED',
            'GL_UNAVAILABLE', 'IC_REFUSED', 'IC_UNAVAILABLE', 'WORKLOAD_IDENTITY_REFUSED', 'WORKLOAD_IDENTITY_UNAVAILABLE')));
