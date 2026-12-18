package clients

import (
	"context"
	"errors"
	"strings"
	"testing"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// XC-16: a treasury transfer is sent from the status its own state machine
// sends it from. A same-entity transfer leaves from APPROVED. A cross-entity
// transfer needs a second control (authorize) and leaves from AUTHORIZED;
// treasury refuses to execute one that is only APPROVED. BNK-06 accepts
// exactly that pair, so a cross-entity transfer is neither refused (the
// bug: BNK-06 accepted APPROVED only, so every cross-entity payment failed
// with a fingerprint mismatch) nor sendable without its authorization.

// xc16Body is treasury's GET /v1/treasury/transfers/{id}/fingerprint answer.
func xc16Body(status, crossEntity string) string {
	b := `{"transfer_id":"tr-1","status":"` + status + `","fingerprint":"sha256:x","source_bank_account_id":"src","target_bank_account_id":"tgt","amount":"250.5","currency_code":"USD","value_date":"2099-12-31","purpose":"funding"`
	if crossEntity != "" {
		b += `,"is_cross_entity":` + crossEntity
	}
	return b + "}"
}

func TestXC16_TheStatusAcceptedDependsOnCrossEntity(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, status, crossEntity string
		want                      error // nil: accepted
	}{
		{"cross-entity, authorized", "AUTHORIZED", "true", nil},
		{"same-entity, approved", "APPROVED", "false", nil},
		// The second control cannot be skipped by calling BNK-06 directly.
		{"cross-entity, only approved", "APPROVED", "true", domain.ErrTreasuryFingerprintMismatch},
		// A same-entity transfer is never authorized; the state is not one
		// treasury sends from.
		{"same-entity, authorized", "AUTHORIZED", "false", domain.ErrTreasuryFingerprintMismatch},
		{"cross-entity, already submitted", "SUBMITTED", "true", domain.ErrTreasuryFingerprintMismatch},
		{"cross-entity, ledger posted", "LEDGER_POSTED", "true", domain.ErrTreasuryFingerprintMismatch},
		{"cross-entity, pending approval", "PENDING_APPROVAL", "true", domain.ErrTreasuryFingerprintMismatch},
		// A treasury that does not say whether the transfer is cross-entity
		// cannot be judged: unavailable (503), not a guess.
		{"flag missing, approved", "APPROVED", "", ErrTransferFingerprintUnavailable},
		{"flag missing, authorized", "AUTHORIZED", "", ErrTransferFingerprintUnavailable},
		{"flag null", "APPROVED", "null", ErrTransferFingerprintUnavailable},
		{"flag not a boolean", "AUTHORIZED", `"true"`, ErrTransferFingerprintUnavailable},
	} {
		got, err := treasuryServer(t, 200, xc16Body(c.status, c.crossEntity)).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x")
		if c.want == nil {
			if err != nil {
				t.Errorf("%s: refused (%v), want accepted", c.name, err)
				continue
			}
			if want := (domain.AuthorizedSubject{PayerAccountRef: "src", PayeeRef: "tgt", Amount: "250.5", Currency: "USD", ExecutionDate: "2099-12-31"}); *got != want {
				t.Errorf("%s: subject %+v, want %+v", c.name, *got, want)
			}
			continue
		}
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}

// The fingerprint still has to match: an authorized cross-entity transfer
// with a different fingerprint is refused.
func TestXC16_AuthorizedCrossEntityStillNeedsTheFingerprint(t *testing.T) {
	body := strings.Replace(xc16Body("AUTHORIZED", "true"), "sha256:x", "sha256:other", 1)
	if _, err := treasuryServer(t, 200, body).AuthorizedTransferSubject(context.Background(), "t-1", "tr-1", "sha256:x"); !errors.Is(err, domain.ErrTreasuryFingerprintMismatch) {
		t.Fatalf("got %v, want a fingerprint mismatch", err)
	}
}
