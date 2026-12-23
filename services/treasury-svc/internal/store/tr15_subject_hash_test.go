package store

import (
	"errors"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-15 (A26): the protected-field hash binds the value date and purpose.

func tr15Transfer() *domain.TreasuryTransfer {
	t := &domain.TreasuryTransfer{Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		ValueDate: "2027-01-04", Purpose: "sweep to operating"}
	t.ProtectedFieldHash = transferSubjectHash(t.Amount, t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.ValueDate, t.Purpose, t.TransferType, t.ChargeBearer)
	return t
}

func TestTR15_SubjectHashFormat(t *testing.T) {
	h := tr15Transfer().ProtectedFieldHash
	if !strings.HasPrefix(h, protectedHashV3Prefix) || len(h) > 64 {
		t.Fatalf("hash %q: want the %q marker and at most 64 characters (VARCHAR(64))", h, protectedHashV3Prefix)
	}
	// Same amount at the column's scale: the same hash, as A34 requires.
	if transferSubjectHash("250.5000", "USD", "src-1", "tgt-2", "2027-01-04", "sweep to operating", "", "") != h {
		t.Fatal("the hash depends on the amount's rendering, not its value")
	}
}

func TestTR15_SubjectHashMatches(t *testing.T) {
	if !transferSubjectHashMatches(tr15Transfer()) {
		t.Fatal("an untouched transfer must verify")
	}
	for name, change := range map[string]func(*domain.TreasuryTransfer){
		"value date":         func(t *domain.TreasuryTransfer) { t.ValueDate = "2027-01-05" },
		"value date cleared": func(t *domain.TreasuryTransfer) { t.ValueDate = "" },
		"purpose":            func(t *domain.TreasuryTransfer) { t.Purpose = "sweep to operating " },
		"purpose cleared":    func(t *domain.TreasuryTransfer) { t.Purpose = "" },
		"amount":             func(t *domain.TreasuryTransfer) { t.Amount = "250.5001" },
		"currency":           func(t *domain.TreasuryTransfer) { t.CurrencyCode = "EUR" },
		"source":             func(t *domain.TreasuryTransfer) { t.SourceBankAccountID = "src-9" },
		"target":             func(t *domain.TreasuryTransfer) { t.TargetBankAccountID = "tgt-9" },
		"no hash":            func(t *domain.TreasuryTransfer) { t.ProtectedFieldHash = "" },
		"v3 garbage":         func(t *domain.TreasuryTransfer) { t.ProtectedFieldHash = protectedHashV3Prefix + "x" },
	} {
		tr := tr15Transfer()
		change(tr)
		if transferSubjectHashMatches(tr) {
			t.Errorf("%s changed after hashing, yet the hash still matched", name)
		}
	}
}

// A row hashed before TR-15 (v2, unversioned hex, legacy float) never
// covered a value date or purpose: it verifies only while it has neither.
func TestTR15_PreTR15HashesStillVerifyWithoutASubjectDate(t *testing.T) {
	legacy := &domain.TreasuryTransfer{Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2"}
	for name, stored := range map[string]string{
		"v2":         protectedFieldHash("250.5", "USD", "src-1", "tgt-2"),
		"exact hex":  hashProtectedFields("250.5000", "USD", "src-1", "tgt-2"),
		"legacy hex": legacyProtectedFieldHash("250.5", "USD", "src-1", "tgt-2"),
	} {
		tr := *legacy
		tr.ProtectedFieldHash = stored
		if !transferSubjectHashMatches(&tr) {
			t.Errorf("%s: a pre-TR-15 transfer without a value date or purpose must still verify", name)
		}
		dated := tr
		dated.ValueDate = "2027-01-04"
		if transferSubjectHashMatches(&dated) {
			t.Errorf("%s: a value date added to a pre-TR-15 row was accepted", name)
		}
		withPurpose := tr
		withPurpose.Purpose = "x"
		if transferSubjectHashMatches(&withPurpose) {
			t.Errorf("%s: a purpose added to a pre-TR-15 row was accepted", name)
		}
	}
	// A v3 row cannot be passed off as a v2 one by rewriting its hash.
	tr := tr15Transfer()
	tr.ProtectedFieldHash = protectedFieldHash(tr.Amount, tr.CurrencyCode, tr.SourceBankAccountID, tr.TargetBankAccountID)
	if transferSubjectHashMatches(tr) {
		t.Error("a dated transfer verified against a v2 hash that never covered its date")
	}
}

func TestTR15_VerifyTransferSubject(t *testing.T) {
	var s PgStore
	if err := s.VerifyTransferSubject(tr15Transfer()); err != nil {
		t.Fatalf("untouched transfer: %v", err)
	}
	tr := tr15Transfer()
	tr.ValueDate = "2027-02-01"
	if err := s.VerifyTransferSubject(tr); !errors.Is(err, domain.ErrTransferHashMismatch) {
		t.Fatalf("changed value date: err = %v, want ErrTransferHashMismatch", err)
	}
}
