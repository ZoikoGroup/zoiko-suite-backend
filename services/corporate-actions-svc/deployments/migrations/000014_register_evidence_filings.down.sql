DROP POLICY IF EXISTS share_register_filings_tenant_isolation ON share_register_filings;
DROP POLICY IF EXISTS register_evidence_tenant_isolation ON register_evidence;
DROP TRIGGER IF EXISTS trg_share_register_filings_guard ON share_register_filings;
DROP TRIGGER IF EXISTS trg_register_evidence_guard ON register_evidence;
DROP TABLE IF EXISTS share_register_filings;
DROP TABLE IF EXISTS register_evidence;
DROP FUNCTION IF EXISTS register_evidence_filings_guard();
