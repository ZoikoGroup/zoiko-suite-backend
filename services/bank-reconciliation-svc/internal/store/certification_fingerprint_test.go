package store

import (
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// Golden vector and sensitivity of the fingerprint digest (BR-13 D1 acceptance: "golden digest vectors", "changed
// child amount/status/policy changes digest", "reordered sets stable"). Pure: no database.

func fpRun() *domain.ReconciliationRun {
	return &domain.ReconciliationRun{RunID: "run-1", LegalEntityID: "le-1", BankAccountID: "acct-1", StatementDate: "2026-11-30"}
}

func fpEvidence() map[string]any {
	return map[string]any{
		"matched_line_ids": []any{"a", "b"},
		"items":            []any{map[string]any{"id": "i1", "amount": "10.50", "status": "APPROVED"}},
		"policy":           map[string]any{"max_unmatched_count": 0, "max_unresolved_amount": "0"},
		"balance":          map[string]any{"result": "PASS", "unexplained_difference": "0.00"},
	}
}

// goldenFingerprint is the digest of fpRun/fpEvidence under fingerprint version 1. If this changes, the algorithm or
// the canonical form changed: that is a new fingerprint version, never an edit of version 1.
// Verified independently in Python (json.dumps sort_keys, no spaces, then SHA-256): the same digest, so it is a
// cross-runtime vector, not just a Go self-check.
const goldenFingerprint = "20bd5315fdfbb0618fb80517a36cbfe267bc9b2f151ebf599ff702c6693c8763"

func TestFingerprintOf_GoldenVector(t *testing.T) {
	got, err := fingerprintOf("tenant-1", fpRun(), fpEvidence())
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{64}$`, got)
	require.Equal(t, goldenFingerprint, got)
}

func TestFingerprintOf_Sensitivity(t *testing.T) {
	base, err := fingerprintOf("tenant-1", fpRun(), fpEvidence())
	require.NoError(t, err)

	same, _ := fingerprintOf("tenant-1", fpRun(), fpEvidence())
	require.Equal(t, base, same, "deterministic")

	// Map key order is not significant (canonical JSON sorts keys).
	reordered := map[string]any{
		"balance":          map[string]any{"unexplained_difference": "0.00", "result": "PASS"},
		"policy":           map[string]any{"max_unresolved_amount": "0", "max_unmatched_count": 0},
		"items":            []any{map[string]any{"status": "APPROVED", "amount": "10.50", "id": "i1"}},
		"matched_line_ids": []any{"a", "b"},
	}
	got, _ := fingerprintOf("tenant-1", fpRun(), reordered)
	require.Equal(t, base, got)

	mutations := map[string]func(map[string]any){
		"child amount": func(e map[string]any) { e["items"].([]any)[0].(map[string]any)["amount"] = "10.51" },
		"child status": func(e map[string]any) { e["items"].([]any)[0].(map[string]any)["status"] = "CLEARED" },
		"policy":       func(e map[string]any) { e["policy"].(map[string]any)["max_unmatched_count"] = 1 },
		"balance":      func(e map[string]any) { e["balance"].(map[string]any)["unexplained_difference"] = "0.01" },
		"sequence":     func(e map[string]any) { e["matched_line_ids"] = []any{"b", "a"} },
		"added member": func(e map[string]any) { e["matched_line_ids"] = []any{"a", "b", "c"} },
	}
	for name, mutate := range mutations {
		e := fpEvidence()
		mutate(e)
		d, err := fingerprintOf("tenant-1", fpRun(), e)
		require.NoError(t, err, name)
		require.NotEqual(t, base, d, "%s must change the digest", name)
	}

	other := fpRun()
	other.RunID = "run-2"
	d, _ := fingerprintOf("tenant-1", other, fpEvidence())
	require.NotEqual(t, base, d, "the run is bound")
	d, _ = fingerprintOf("tenant-2", fpRun(), fpEvidence())
	require.NotEqual(t, base, d, "the tenant is bound")
}

func TestFingerprintOf_RefusesFloats(t *testing.T) {
	e := fpEvidence()
	e["balance"].(map[string]any)["unexplained_difference"] = 0.1
	_, err := fingerprintOf("tenant-1", fpRun(), e)
	require.Error(t, err, "a float in the evidence is refused, never hashed (no floats in the canonical form)")
}
