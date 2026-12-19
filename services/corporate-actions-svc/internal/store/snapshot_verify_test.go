package store

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
)

// A certified snapshot verifies from what was stored: the stored cap table hashes to its content_hash, whatever has
// happened to evidence links since. Nothing in the supersession / restriction code touches snapshots, and the
// replacement does not rewrite them (no network, no database needed).
func TestCertifiedSnapshotStillVerifiesAfterEvidenceSupersession(t *testing.T) {
	ct := domain.CapTable{LegalEntityID: "le-1", AsOf: "2026-02-01", HolderIdentity: "UNVERIFIED", Reconciled: true,
		Classes: []domain.ClassCapTable{{ShareClassID: "shc-1", ClassCode: "ORD", AuthorizedQuantity: 1000, IssuedQuantity: 600, Reconciled: true,
			Holders: []domain.HolderPosition{{HolderID: "alice", Quantity: 600, Percent: 100}}}}}
	hash, err := hashCapTable(ct)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(ct) // what ownership_snapshots.cap_table holds
	var back domain.CapTable
	if err := json.Unmarshal(stored, &back); err != nil {
		t.Fatal(err)
	}
	if again, _ := hashCapTable(back); again != hash {
		t.Fatalf("the stored snapshot no longer verifies: %s != %s", again, hash)
	}
	src, err := os.ReadFile("evidence_link.go")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.ToLower(string(src)), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "//") {
			lines = append(lines, l)
		}
	}
	code := strings.Join(lines, "\n")
	for _, forbidden := range []string{"ownership_snapshots", "update register_evidence", "delete from"} {
		if strings.Contains(code, forbidden) {
			t.Errorf("evidence_link.go must not touch %q: supersession and restriction only append", forbidden)
		}
	}
}
