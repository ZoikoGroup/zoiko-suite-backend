package domain

import "testing"

func TestLedgerFingerprint(t *testing.T) {
	txns := []FingerprintTxn{{"t1", "EFFECTIVE", ""}, {"t2", "SUPERSEDED", ""}, {"t3", "EFFECTIVE", "t2"}}
	classes := []FingerprintClass{{"c1", 1000, "ACTIVE"}, {"c2", 50, "ACTIVE"}}
	base := LedgerFingerprint(txns, classes)
	if len(base) != 64 || base != LedgerFingerprint(txns, classes) {
		t.Fatal("the fingerprint is a deterministic sha256")
	}
	// Order does not matter.
	if base != LedgerFingerprint([]FingerprintTxn{txns[2], txns[0], txns[1]}, []FingerprintClass{classes[1], classes[0]}) {
		t.Fatal("input order must not change the fingerprint")
	}
	// Registering a transaction does not change the ledger.
	reg := append([]FingerprintTxn(nil), txns...)
	reg[0].Status = "REGISTERED"
	if base != LedgerFingerprint(reg, classes) {
		t.Fatal("EFFECTIVE to REGISTERED must not change the fingerprint")
	}
	changes := map[string]string{
		"a new transaction": LedgerFingerprint(append(append([]FingerprintTxn(nil), txns...), FingerprintTxn{"t4", "EFFECTIVE", ""}), classes),
		"a reversal":        LedgerFingerprint([]FingerprintTxn{{"t1", "SUPERSEDED", ""}, txns[1], txns[2]}, classes),
		"authorised qty":    LedgerFingerprint(txns, []FingerprintClass{{"c1", 1001, "ACTIVE"}, classes[1]}),
		"class closed":      LedgerFingerprint(txns, []FingerprintClass{{"c1", 1000, "CLOSED"}, classes[1]}),
		"class added":       LedgerFingerprint(txns, append(append([]FingerprintClass(nil), classes...), FingerprintClass{"c3", 1, "ACTIVE"})),
		"reversal link":     LedgerFingerprint([]FingerprintTxn{txns[0], txns[1], {"t3", "EFFECTIVE", "t1"}}, classes),
	}
	for name, fp := range changes {
		if fp == base {
			t.Errorf("%s must change the fingerprint", name)
		}
	}
}

func TestCertificationStatusMachine(t *testing.T) {
	all := []CertificationStatus{CertProposed, CertCertified, CertRejected, CertInvalidated, CertRevoked, CertSuperseded}
	allowed := map[[2]CertificationStatus]bool{
		{CertProposed, CertCertified}: true, {CertProposed, CertRejected}: true, {CertProposed, CertSuperseded}: true,
		{CertCertified, CertInvalidated}: true, {CertCertified, CertRevoked}: true, {CertCertified, CertSuperseded}: true,
	}
	for _, from := range all {
		for _, to := range all {
			if got := from.CanMoveTo(to); got != allowed[[2]CertificationStatus{from, to}] {
				t.Errorf("%s -> %s = %v", from, to, got)
			}
		}
	}
}

func TestDistinctPrincipals(t *testing.T) {
	if DistinctPrincipals("Bob ", "bob") || DistinctPrincipals("a", "x", "A") || DistinctPrincipals("  ", "x") {
		t.Fatal("same person (case, spaces) or blank must not count as distinct")
	}
	if !DistinctPrincipals("checker", "maker", "snapper") {
		t.Fatal("a different person is distinct")
	}
}

func TestDecorateNeverUpgradesEvidence(t *testing.T) {
	c := &CapTableCertification{Evidence: []CertificationEvidence{{EvidenceID: "e1", DocumentCheck: "NOT_CHECKED"}, {EvidenceID: "e2", DocumentCheck: "VERIFIED"}}}
	c.Decorate()
	if c.Evidence[0].Standing != "UNVERIFIED" || c.Evidence[1].Standing != "VERIFIED" || c.HolderIdentity != "UNVERIFIED" || c.RegistryAcceptance != "NOT_CONNECTED" {
		t.Fatalf("%+v", c)
	}
}
