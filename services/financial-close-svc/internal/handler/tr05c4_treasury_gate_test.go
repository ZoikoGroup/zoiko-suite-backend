package handler_test

// Tracker TR-05c4 (ZS-FIN-CTO-002 T8 "block affected close"): treasury's close blockers are the TREASURY_TRANSFER gate,
// read under PC-05b's per-entity mode (default deny outside ENV=local).

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

type stubTreasuryBlockers struct {
	blockers []domain.TreasuryCloseBlocker
	err      error
	calls    int
	tenant   string
	entity   string
	through  time.Time
}

func (s *stubTreasuryBlockers) GetTreasuryCloseBlockers(_ context.Context, tenantID, _, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error) {
	s.calls++
	s.tenant, s.entity, s.through = tenantID, legalEntityID, through
	return s.blockers, s.err
}

var heldTransfer = domain.TreasuryCloseBlocker{Kind: domain.TreasuryBlockerJournalHeld, TransferID: "tr-1", SourceLegalEntityID: "le-1",
	TargetLegalEntityID: "le-2", Amount: "100.0000", CurrencyCode: "USD", AffectsFrom: "2024-03-29",
	Reason: "the credit leg is not evidenced (no confirmed inbound credit linked)"}

// tr05c4Store is gateStore with a period ending 31 March (UTC) and the other PC-05b gates OFF, so only treasury's decides.
func tr05c4Store() *stubStore {
	s := gateStore()
	s.periods["fp-open"].PeriodEnd = time.Date(2024, 3, 31, 23, 59, 59, 0, time.UTC)
	future := time.Now().Add(time.Hour)
	pc05bApproved(s, "m-fin-off", domain.GateFinancialControl, "", domain.GateModeOff, 1, &future)
	pc05bSubOff(s)
	return s
}

func tr05c4Router(s *stubStore, src handler.TreasuryCloseBlockerSource, local, localOn, ceiling bool) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubClients{}, testSigningKey, zap.NewNop()).
		SetCloseGateEnforced(false).SetSubledgerControlGateEnforced(false).SetCloseGateModes(local, false, false).
		SetTreasuryTransferGate(src, localOn, ceiling)
	handler.RegisterRoutes(r, h)
	return r
}

func tr05c4Lock(r chi.Router) (int, string) {
	rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1")
	return rr.Code, rr.Body.String()
}

func tr05c4Gate(t *testing.T, rel domain.CloseReliance) domain.RelianceGateMode {
	t.Helper()
	for _, g := range rel.GateModes {
		if g.Gate == domain.GateTreasuryTransfer {
			return g
		}
	}
	t.Fatalf("no TREASURY_TRANSFER gate in %+v", rel.GateModes)
	return domain.RelianceGateMode{}
}

// Outside ENV=local an entity with no recorded mode is ENFORCE: treasury is asked through the period's last day and a
// blocker refuses the close, naming the transfer.
func TestTR05c4_ABlockerRefusesTheCloseByDefault(t *testing.T) {
	s := tr05c4Store()
	src := &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{heldTransfer}}
	code, body := tr05c4Lock(tr05c4Router(s, src, false, false, false))
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, "treasury_transfer_blocked: 1 cross-entity treasury transfer blocking the close: transfer tr-1 JOURNAL_HELD from 2024-03-29") {
		t.Fatalf("expected the close blocked: %d %s", code, body)
	}
	if src.calls != 1 || src.entity != "le-1" || src.tenant != testTenantID || !src.through.Equal(time.Date(2024, 3, 31, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("asked %d times for %s/%s through %s", src.calls, src.tenant, src.entity, src.through)
	}
	if s.periods["fp-open"].CloseStatus != "CLOSE_REVIEW" {
		t.Fatal("the period must not close")
	}
	// The readiness view says the same.
	rr := doReq(tr05c4Router(s, src, false, false, false), http.MethodGet, "/v1/close/periods/fp-open/readiness", nil, "principal-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"is_ready":false`) || !strings.Contains(rr.Body.String(), "treasury_transfer_blocked") {
		t.Fatalf("readiness: %d %s", rr.Code, rr.Body.String())
	}
}

// Nothing blocks: the close passes and its evidence names the gate, its mode and the day treasury was asked through.
func TestTR05c4_NothingBlockingIsRecorded(t *testing.T) {
	s := tr05c4Store()
	src := &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{}}
	if code, body := tr05c4Lock(tr05c4Router(s, src, false, false, false)); code != http.StatusOK {
		t.Fatalf("nothing blocks: %d %s", code, body)
	}
	rel := pc05bReliance(t, s)
	g := tr05c4Gate(t, rel)
	if g.Mode != domain.GateModeEnforce || g.Source != "default_deny" || rel.TreasuryCloseBlockersThrough == nil ||
		*rel.TreasuryCloseBlockersThrough != "2024-03-31" || len(rel.GateModes) != 3 {
		t.Fatalf("reliance %+v", rel)
	}
}

// Treasury cannot answer: ENFORCE refuses the close (503), a permission refusal says so (403); never "nothing blocks".
func TestTR05c4_NoAnswerRefusesTheClose(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"outage", domain.ErrTreasuryUnavailable, http.StatusServiceUnavailable, "readiness_check_failed"},
		{"not permitted", domain.ErrTreasuryCloseBlockersForbidden, http.StatusForbidden, "treasury_close_blockers_not_permitted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := tr05c4Store()
			code, body := tr05c4Lock(tr05c4Router(s, &stubTreasuryBlockers{err: c.err}, false, false, false))
			if code != c.code || !strings.Contains(body, c.want) {
				t.Fatalf("got %d %s", code, body)
			}
			if s.periods["fp-open"].CloseStatus != "CLOSE_REVIEW" {
				t.Fatal("the period must not close")
			}
		})
	}
	// Wired without a source (a wiring mistake): refused, never treated as nothing blocking.
	s := tr05c4Store()
	if code, _ := tr05c4Lock(tr05c4Router(s, nil, false, false, false)); code != http.StatusServiceUnavailable {
		t.Fatalf("no source: %d", code)
	}
}

// OBSERVE asks treasury and records what would have blocked (or that it could not ask) without blocking; OFF does not ask.
func TestTR05c4_ObserveAndOff(t *testing.T) {
	future := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name string
		src  *stubTreasuryBlockers
		want string
	}{
		{"a blocker", &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{heldTransfer}}, "treasury_transfer_blocked: 1 "},
		{"no answer", &stubTreasuryBlockers{err: domain.ErrTreasuryUnavailable}, "treasury_transfers: not checked: treasury-svc unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := tr05c4Store()
			pc05bApproved(s, "m-trs", domain.GateTreasuryTransfer, "", domain.GateModeObserve, 1, &future)
			if code, body := tr05c4Lock(tr05c4Router(s, c.src, false, false, false)); code != http.StatusOK {
				t.Fatalf("observe must not block: %d %s", code, body)
			}
			rel := pc05bReliance(t, s)
			if c.src.calls != 1 || len(rel.ObservedIssues) != 1 || !strings.HasPrefix(rel.ObservedIssues[0], c.want) ||
				tr05c4Gate(t, rel).Source != "mode m-trs v1" || rel.TreasuryCloseBlockersThrough == nil {
				t.Fatalf("calls %d reliance %+v", c.src.calls, rel)
			}
		})
	}
	s := tr05c4Store()
	pc05bApproved(s, "m-trs", domain.GateTreasuryTransfer, "", domain.GateModeOff, 1, &future)
	src := &stubTreasuryBlockers{err: domain.ErrTreasuryUnavailable}
	if code, body := tr05c4Lock(tr05c4Router(s, src, false, false, false)); code != http.StatusOK || src.calls != 0 {
		t.Fatalf("off: %d %s, %d calls", code, body, src.calls)
	}
	rel := pc05bReliance(t, s)
	if tr05c4Gate(t, rel).Mode != domain.GateModeOff || rel.TreasuryCloseBlockersThrough != nil {
		t.Fatalf("off reliance %+v", rel)
	}
	// An OFF whose provisional period is over is ENFORCE again.
	past := time.Now().Add(-time.Minute)
	s = tr05c4Store()
	pc05bApproved(s, "m-trs", domain.GateTreasuryTransfer, "", domain.GateModeOff, 1, &past)
	if code, _ := tr05c4Lock(tr05c4Router(s, &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{heldTransfer}}, false, false, false)); code != http.StatusUnprocessableEntity {
		t.Fatalf("expired off must enforce: %d", code)
	}
}

// In ENV=local an entity with no recorded mode follows TREASURY_TRANSFER_GATE_MODE; the deployment setting raises an OFF
// entity to ENFORCE and never lowers one.
func TestTR05c4_LocalDefaultAndDeploymentRaise(t *testing.T) {
	blocked := func() *stubTreasuryBlockers {
		return &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{heldTransfer}}
	}
	src := blocked()
	if code, _ := tr05c4Lock(tr05c4Router(tr05c4Store(), src, true, false, false)); code != http.StatusOK || src.calls != 0 {
		t.Fatalf("local default off: %d, %d calls", code, src.calls)
	}
	src = blocked()
	if code, _ := tr05c4Lock(tr05c4Router(tr05c4Store(), src, true, true, false)); code != http.StatusUnprocessableEntity || src.calls != 1 {
		t.Fatalf("local default enforce: %d, %d calls", code, src.calls)
	}
	future := time.Now().Add(time.Hour)
	s := tr05c4Store()
	pc05bApproved(s, "m-trs", domain.GateTreasuryTransfer, "", domain.GateModeOff, 1, &future)
	if code, _ := tr05c4Lock(tr05c4Router(s, blocked(), false, false, true)); code != http.StatusUnprocessableEntity {
		t.Fatalf("the deployment setting must raise OFF: %d", code)
	}
	// A book stricter than the entity's makes the entity's close that strict.
	s = tr05c4Store()
	pc05bApproved(s, "m-trs", domain.GateTreasuryTransfer, "", domain.GateModeOff, 1, &future)
	pc05bApproved(s, "m-trs-book", domain.GateTreasuryTransfer, "STATUTORY", domain.GateModeEnforce, 1, nil)
	if code, _ := tr05c4Lock(tr05c4Router(s, blocked(), false, false, false)); code != http.StatusUnprocessableEntity {
		t.Fatalf("an enforced book must gate the close: %d", code)
	}
}

// Unreadable modes refuse the close; the effective view and the request endpoint know the gate.
func TestTR05c4_ModesViewAndRequest(t *testing.T) {
	s := tr05c4Store()
	s.closeGateModesErr = context.DeadlineExceeded
	if code, _ := tr05c4Lock(tr05c4Router(s, &stubTreasuryBlockers{blockers: []domain.TreasuryCloseBlocker{}}, false, false, false)); code != http.StatusServiceUnavailable {
		t.Fatalf("unreadable modes: %d", code)
	}
	s = tr05c4Store()
	r := tr05c4Router(s, &stubTreasuryBlockers{}, false, false, false)
	rr := doReq(r, http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1", nil, "viewer-1")
	var eff struct {
		Gates []domain.RelianceGateMode `json:"gates"`
	}
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &eff) != nil || len(eff.Gates) != 3 ||
		eff.Gates[2].Gate != domain.GateTreasuryTransfer || eff.Gates[2].Mode != domain.GateModeEnforce || eff.Gates[2].Source != "default_deny" {
		t.Fatalf("effective: %d %s", rr.Code, rr.Body.String())
	}
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	rr = doReqIfMatch(r, http.MethodPost, "/v1/close/gate-modes", map[string]any{"legal_entity_id": "le-1", "gate": "TREASURY_TRANSFER",
		"mode": "OBSERVE", "reason": "dry run", "provisional_until": future, "change_control_ref": "CHG-9"}, "controller-1", testTenantID, "k-trs", "")
	if rr.Code != http.StatusAccepted || !strings.Contains(rr.Body.String(), `"gate":"TREASURY_TRANSFER"`) {
		t.Fatalf("request: %d %s", rr.Code, rr.Body.String())
	}
	// Without the gate wired (behaviour before TR-05c4) the view names only the two PC-05b gates.
	rr = doReq(pc05bRouter(tr05c4Store(), &stubClients{}, false), http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1", nil, "viewer-1")
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "TREASURY_TRANSFER") {
		t.Fatalf("not wired: %d %s", rr.Code, rr.Body.String())
	}
}
