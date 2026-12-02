package domain

import "time"

// CountBy is one bucket of a grouped count: a classification or a status and
// how many documents are in it.
type CountBy struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// DocumentsSummary is the aggregate behind the Document Vault console's figures
// for ONE legal entity. Every number is counted from the vault's own rows; the
// summary never samples and never includes another tenant's documents (the read
// runs under the caller's tenant, so row-level security applies).
//
// It deliberately carries no integrity or retention figures: those are
// per-document facts the vault answers one document at a time (verify-digest,
// retention states), and a count of them here would be a guess.
type DocumentsSummary struct {
	Total int `json:"total"`
	// Declared documents are those with a declared record version.
	Declared int `json:"declared"`
	// Unclassified documents have no CONFIRMED or RESTRICTED classification
	// record, the same definition ListUnclassified uses.
	Unclassified     int        `json:"unclassified"`
	VersionsTotal    int        `json:"versions_total"`
	ByClassification []CountBy  `json:"by_classification"`
	ByStatus         []CountBy  `json:"by_status"`
	LastUpdatedAt    *time.Time `json:"last_updated_at,omitempty"`
}
