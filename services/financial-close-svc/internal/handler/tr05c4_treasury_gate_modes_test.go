package handler_test

// Tracker TR-05c4: an unreadable TREASURY_TRANSFER mode refuses the close and the effective view, even when the
// PC-05b gates read fine and treasury reports nothing blocking (no fallback to "no mode recorded").

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

// treasuryModesUnreadable fails only the TREASURY_TRANSFER mode read.
type treasuryModesUnreadable struct{ *stubStore }

func (s treasuryModesUnreadable) ApprovedCloseGateModes(ctx context.Context, legalEntityID, gate string) ([]domain.GateModeSetting, error) {
	if gate == domain.GateTreasuryTransfer {
		return nil, errors.New("treasury mode read failed")
	}
	return s.stubStore.ApprovedCloseGateModes(ctx, legalEntityID, gate)
}

func TestTR05c4_UnreadableTreasuryModeRefuses(t *testing.T) {
	s := tr05c4Store()
	src := &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{}}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	h := handler.New(treasuryModesUnreadable{s}, &stubAuthZ{}, &stubClients{}, testSigningKey, zap.NewNop()).
		SetCloseGateEnforced(false).SetSubledgerControlGateEnforced(false).SetCloseGateModes(false, false, false).
		SetTreasuryTransferGate(src, false, false)
	handler.RegisterRoutes(r, h)

	if code, body := tr05c4Lock(r); code != http.StatusServiceUnavailable {
		t.Fatalf("an unreadable treasury mode must refuse the close: %d %s", code, body)
	}
	if src.calls != 0 {
		t.Fatalf("treasury must not be asked when its gate mode is unknown: %d calls", src.calls)
	}
	if s.periods["fp-open"].CloseStatus == domain.PeriodHardClosed {
		t.Fatal("the period must stay open")
	}
	rr := doReq(r, http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1", nil, "viewer-1")
	if rr.Code == http.StatusOK {
		t.Fatalf("the effective view must not guess the treasury mode: %d %s", rr.Code, rr.Body.String())
	}
}

// Wired without PC-05b's register (SetCloseGateModes not called) the treasury gate still exists and fails closed: no
// recorded mode and no ENV=local marker means ENFORCE, so a blocker refuses the close.
func TestTR05c4_WithoutTheModeRegisterTheGateFailsClosed(t *testing.T) {
	s := tr05c4Store()
	src := &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{heldTransfer}}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubClients{}, testSigningKey, zap.NewNop()).
		SetCloseGateEnforced(false).SetSubledgerControlGateEnforced(false).
		SetTreasuryTransferGate(src, false, false)
	handler.RegisterRoutes(r, h)
	if code, body := tr05c4Lock(r); code != http.StatusUnprocessableEntity || !strings.Contains(body, "tr-1") {
		t.Fatalf("a blocker must refuse the close without the mode register: %d %s", code, body)
	}
	if src.calls != 1 {
		t.Fatalf("treasury must be asked once: %d", src.calls)
	}
}
