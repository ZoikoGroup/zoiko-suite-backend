-- Migration: 000039_certificate_period_authorization.up.sql
-- BR-17h/BR-17j, CTO directive D3.2: the certification of a governed successor run needs a FRESH period
-- authorization (a second, single-use close-service grant scoped to the successor run). The reference of the grant a
-- certificate relied on is recorded with the certificate's authority evidence. Nullable: only governed successors
-- carry one. Re-runnable; the table stays append-only.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE certificate_authority_evidence ADD COLUMN IF NOT EXISTS period_authorization_ref VARCHAR(255);

COMMIT;
