package domain

import "context"

// Scan status of an imported executed instrument (CONTRACT_IMPORT: malware scan and quarantine; an import never
// produces verified execution). A native contract carries no scan status (empty, stored NOT_APPLICABLE).
const (
	ScanNotApplicable = "NOT_APPLICABLE" // storage value for a NATIVE contract; read as empty
	ScanNotScanned    = "NOT_SCANNED"    // a scanner is configured but no result has been recorded
	ScanNotConfigured = "NOT_CONFIGURED" // no scanner endpoint is configured: nothing can ever be scanned
	ScanClean         = "CLEAN"
	ScanInfected      = "INFECTED"
	ScanError         = "ERROR"
)

// ScanResult is the verdict a Scanner returns for an imported artifact.
type ScanResult string

const (
	ScanResultClean    ScanResult = "CLEAN"
	ScanResultInfected ScanResult = "INFECTED"
	ScanResultError    ScanResult = "ERROR"
)

// Scanner is the narrow malware-scan interface for imported instruments. There is NO implementation in this service
// and none is wired: the integration (which scanner, how an artifact is fetched, who may record a result) needs a
// Legal/Security design decision. Fail closed: anything but a recorded CLEAN keeps the import blocked, and ERROR is
// never read as clean.
type Scanner interface {
	Scan(ctx context.Context, ref string) (ScanResult, error)
}

// ImportScanBlocks reports whether the scan status keeps an imported instrument quarantined. Only CLEAN lifts the
// scan block; every other value (including an unknown one) blocks. CLEAN alone does NOT verify an import: the
// provenance gate (EvaluateJurisdictionGate) still refuses every protected action for IMPORTED_UNVERIFIED.
func ImportScanBlocks(status string) bool { return status != ScanClean }
