package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

// Tracker PC-05b (ZS-FIN-CTO-002 D4): the close gates are set per legal entity and book. The stub mirrors the store's
// rules (one pending per scope, next version, no self-approval, weakening needs change control); the database's own
// guards are tested in internal/store/pc05b_gate_mode_integration_test.go.

func (s *stubStore) stubGateScope(m *domain.GateModeSetting) (pending bool, prev *domain.GateModeSetting) {
	for _, x := range s.closeGateModes {
		if x.LegalEntityID != m.LegalEntityID || x.BookID != m.BookID || x.Gate != m.Gate || x.ModeID == m.ModeID {
			continue
		}
		if x.Status == domain.AmendmentStatusPendingApproval {
			pending = true
		}
		if x.Status == domain.AmendmentStatusApproved && (prev == nil || x.Version > prev.Version) {
			prev = x
		}
	}
	return pending, prev
}

func (s *stubStore) RequestCloseGateMode(_ context.Context, m *domain.GateModeSetting, key, hash string) (bool, error) {
	if id, replay, err := s.lookupClaim(key, "RequestCloseGateMode", hash); err != nil || replay {
		if replay {
			*m = *s.closeGateModes[id]
		}
		return replay, err
	}
	pending, prev := s.stubGateScope(m)
	if pending {
		return false, domain.ErrGateModePending
	}
	prevMode := domain.GateModeEnforce
	m.Version = 1
	if prev != nil {
		prevMode, m.Version = prev.Mode, prev.Version+1
	}
	if domain.GateModeStrength(m.Mode) < domain.GateModeStrength(prevMode) && (m.ChangeControlRef == nil || *m.ChangeControlRef == "") {
		return false, domain.ErrGateModeNeedsChangeControl
	}
	m.TenantID, m.Status = testTenantID, domain.AmendmentStatusPendingApproval
	if s.closeGateModes == nil {
		s.closeGateModes = map[string]*domain.GateModeSetting{}
	}
	stored := *m
	s.closeGateModes[m.ModeID] = &stored
	s.recordClaim(key, "RequestCloseGateMode", hash, m.ModeID)
	return false, nil
}

func (s *stubStore) decideStubGateMode(modeID, principalID, reason, command, key, hash string, approve bool, now time.Time, m *domain.GateModeSetting) (bool, error) {
	if id, replay, err := s.lookupClaim(key, command, hash); err != nil || replay {
		if replay {
			*m = *s.closeGateModes[id]
		}
		return replay, err
	}
	cur, ok := s.closeGateModes[modeID]
	if !ok {
		return false, domain.ErrGateModeNotFound
	}
	if cur.Status != domain.AmendmentStatusPendingApproval {
		return false, domain.ErrGateModeNotPending
	}
	status := domain.AmendmentStatusRejected
	if approve {
		if cur.RequestedByPrincipalID == principalID {
			return false, domain.ErrSelfApproval
		}
		if _, prev := s.stubGateScope(cur); (prev == nil && cur.Version != 1) || (prev != nil && cur.Version != prev.Version+1) {
			return false, domain.ErrGateModeStale
		}
		status = domain.AmendmentStatusApproved
	}
	cur.Status, cur.DecidedByPrincipalID, cur.DecidedAt = status, &principalID, &now
	if reason != "" {
		cur.DecisionReason = &reason
	}
	*m = *cur
	s.recordClaim(key, command, hash, modeID)
	return false, nil
}

func (s *stubStore) ApproveCloseGateMode(_ context.Context, modeID, principalID, note string, now time.Time, m *domain.GateModeSetting, key, hash string) (bool, error) {
	return s.decideStubGateMode(modeID, principalID, note, "ApproveCloseGateMode", key, hash, true, now, m)
}

func (s *stubStore) RejectCloseGateMode(_ context.Context, modeID, principalID, reason string, now time.Time, m *domain.GateModeSetting, key, hash string) (bool, error) {
	return s.decideStubGateMode(modeID, principalID, reason, "RejectCloseGateMode", key, hash, false, now, m)
}

func (s *stubStore) GetCloseGateMode(_ context.Context, modeID string) (*domain.GateModeSetting, error) {
	if s.closeGateModesErr != nil {
		return nil, s.closeGateModesErr
	}
	m, ok := s.closeGateModes[modeID]
	if !ok {
		return nil, domain.ErrGateModeNotFound
	}
	cp := *m
	return &cp, nil
}

func (s *stubStore) ListCloseGateModes(_ context.Context, legalEntityID string) ([]domain.GateModeSetting, error) {
	if s.closeGateModesErr != nil {
		return nil, s.closeGateModesErr
	}
	out := []domain.GateModeSetting{}
	for _, m := range s.closeGateModes {
		if m.LegalEntityID == legalEntityID {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func (s *stubStore) ApprovedCloseGateModes(_ context.Context, legalEntityID, gate string) ([]domain.GateModeSetting, error) {
	if s.closeGateModesErr != nil {
		return nil, s.closeGateModesErr
	}
	latest := map[string]domain.GateModeSetting{}
	for _, m := range s.closeGateModes {
		if m.LegalEntityID == legalEntityID && m.Gate == gate && m.Status == domain.AmendmentStatusApproved {
			if cur, ok := latest[m.BookID]; !ok || m.Version > cur.Version {
				latest[m.BookID] = *m
			}
		}
	}
	out := []domain.GateModeSetting{}
	for _, m := range latest {
		out = append(out, m)
	}
	return out, nil
}

// pc05bRouter builds the handler as production does outside ENV=local (local=false) or on a developer machine.
func pc05bRouter(s *stubStore, cl *stubClients, local bool) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, cl, testSigningKey, zap.NewNop()).
		SetCloseGateEnforced(false).SetSubledgerControlGateEnforced(false).SetCloseGateModes(local, false, false)
	handler.RegisterRoutes(r, h)
	return r
}

// pc05bApproved records an approved mode directly (the request/approve path has its own tests).
func pc05bApproved(s *stubStore, id, gate, book, mode string, version int, provisional *time.Time) {
	if s.closeGateModes == nil {
		s.closeGateModes = map[string]*domain.GateModeSetting{}
	}
	decider := "approver-2"
	s.closeGateModes[id] = &domain.GateModeSetting{ModeID: id, TenantID: testTenantID, LegalEntityID: "le-1", BookID: book, Gate: gate,
		Mode: mode, Version: version, Status: domain.AmendmentStatusApproved, Reason: "r", ProvisionalUntil: provisional,
		RequestedByPrincipalID: "controller-1", DecidedByPrincipalID: &decider}
}

func pc05bReliance(t *testing.T, s *stubStore) domain.CloseReliance {
	t.Helper()
	if len(s.evidence) == 0 {
		t.Fatal("no close evidence recorded")
	}
	var rel domain.CloseReliance
	if err := json.Unmarshal([]byte(s.evidence[len(s.evidence)-1].RelianceManifest), &rel); err != nil {
		t.Fatal(err)
	}
	return rel
}

// Default deny: outside ENV=local an entity with no recorded mode is ENFORCE, so the engine gate is asked even though the
// deployment-wide FINCTRL_CLOSE_GATE_MODE is off.
func TestPC05b_NoModeIsEnforcedOutsideLocal(t *testing.T) {
	s := gateStore()
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: false, Configured: true, BlockingCount: 2}}
	r := pc05bRouter(s, cl, false)
	rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1")
	if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "financial_controls: 2 mandatory control(s) not certified") {
		t.Fatalf("expected the close blocked by default: %d %s", rr.Code, rr.Body.String())
	}
	if cl.closeGateCalls != 1 {
		t.Fatalf("the engine gate must be asked, %d calls", cl.closeGateCalls)
	}
	rr = doReq(r, http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1", nil, "viewer-1")
	if rr.Code != http.StatusOK || strings.Count(rr.Body.String(), `"mode":"ENFORCE","source":"default_deny"`) != 2 {
		t.Fatalf("effective modes: %d %s", rr.Code, rr.Body.String())
	}
}

// In ENV=local an entity with no recorded mode keeps the deployment-wide setting (here off), as before PC-05b.
func TestPC05b_LocalFallsBackToTheDeploymentSetting(t *testing.T) {
	s := gateStore()
	cl := &stubClients{closeGateErr: domain.ErrFinancialControlUnavailable}
	r := pc05bRouter(s, cl, true)
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusOK {
		t.Fatalf("local default off: %d %s", rr.Code, rr.Body.String())
	}
	if cl.closeGateCalls != 0 {
		t.Fatalf("an OFF gate is never asked, %d calls", cl.closeGateCalls)
	}
}

// OBSERVE asks the gate, records what it would have blocked in the close evidence, and blocks nothing; a gate that
// cannot be asked is recorded too.
func TestPC05b_ObserveRecordsAndDoesNotBlock(t *testing.T) {
	future := time.Now().Add(24 * time.Hour)
	for _, c := range []struct {
		name string
		cl   *stubClients
		want string
	}{
		{"closed gate", &stubClients{closeGate: &domain.CloseGateResponse{Open: false, Configured: true, BlockingCount: 1}}, "financial_controls: 1 mandatory control(s) not certified"},
		{"gate unavailable", &stubClients{closeGateErr: domain.ErrFinancialControlUnavailable}, "financial_controls: not checked: financial-control-svc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := gateStore()
			pc05bApproved(s, "m-fin", domain.GateFinancialControl, "", domain.GateModeObserve, 1, &future)
			pc05bApproved(s, "m-sub", domain.GateSubledgerControl, "", domain.GateModeOff, 1, &future)
			r := pc05bRouter(s, c.cl, false)
			if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusOK {
				t.Fatalf("observe must not block: %d %s", rr.Code, rr.Body.String())
			}
			if c.cl.closeGateCalls != 1 {
				t.Fatalf("observe must ask the gate, %d calls", c.cl.closeGateCalls)
			}
			rel := pc05bReliance(t, s)
			if rel.FinancialControlGate != "observe" || rel.SubledgerControlGate != "off" || len(rel.ObservedIssues) == 0 ||
				!strings.HasPrefix(rel.ObservedIssues[0], c.want) || len(rel.GateModes) != 2 || rel.GateModes[0].Source != "mode m-fin v1" {
				t.Fatalf("reliance: %+v", rel)
			}
		})
	}
}

// An OFF or OBSERVE mode outside ENV=local counts only while provisional; then the gate is enforced again.
func TestPC05b_ProvisionalModeExpires(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	s := gateStore()
	pc05bApproved(s, "m-fin", domain.GateFinancialControl, "", domain.GateModeOff, 1, &past)
	pc05bSubOff(s)
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: false, Configured: true, BlockingCount: 1}}
	r := pc05bRouter(s, cl, false)
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusUnprocessableEntity || !pc05bFinBlocked(rr.Body.String()) {
		t.Fatalf("an expired OFF must enforce: %d %s", rr.Code, rr.Body.String())
	}
}

// A book scope stricter than the entity's makes the entity's close that strict.
func TestPC05b_StrictestBookApplies(t *testing.T) {
	future := time.Now().Add(time.Hour)
	s := gateStore()
	pc05bApproved(s, "m-ent", domain.GateFinancialControl, "", domain.GateModeOff, 1, &future)
	pc05bApproved(s, "m-book", domain.GateFinancialControl, "STATUTORY", domain.GateModeEnforce, 1, nil)
	pc05bSubOff(s)
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: false, Configured: true, BlockingCount: 1}}
	if rr := doReq(pc05bRouter(s, cl, false), http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusUnprocessableEntity || !pc05bFinBlocked(rr.Body.String()) {
		t.Fatalf("the enforced book must gate the close: %d %s", rr.Code, rr.Body.String())
	}
}

// The modes cannot be read: the close is refused, never treated as OFF.
func TestPC05b_UnreadableModesRefuseTheClose(t *testing.T) {
	s := gateStore()
	s.closeGateModesErr = errors.New("db down")
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: true, Configured: true}}
	r := pc05bRouter(s, cl, true)
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503: %d %s", rr.Code, rr.Body.String())
	}
	if s.periods["fp-open"].CloseStatus != "CLOSE_REVIEW" {
		t.Fatal("the period must not close")
	}
}

// The deployment-wide setting raises an OFF entity to ENFORCE; it never lowers one.
func TestPC05b_DeploymentSettingOnlyRaises(t *testing.T) {
	future := time.Now().Add(time.Hour)
	s := gateStore()
	pc05bApproved(s, "m-fin", domain.GateFinancialControl, "", domain.GateModeOff, 1, &future)
	pc05bSubOff(s)
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: false, Configured: true, BlockingCount: 1}}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, &stubAuthZ{}, cl, testSigningKey, zap.NewNop()).
		SetSubledgerControlGateEnforced(false).SetCloseGateModes(false, true, false))
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusUnprocessableEntity || !pc05bFinBlocked(rr.Body.String()) {
		t.Fatalf("FINCTRL_CLOSE_GATE_MODE=enforce must raise OFF: %d %s", rr.Code, rr.Body.String())
	}
	// Without the deployment setting the same OFF mode closes.
	s2 := gateStore()
	pc05bApproved(s2, "m-fin", domain.GateFinancialControl, "", domain.GateModeOff, 1, &future)
	pc05bSubOff(s2)
	if rr := doReq(pc05bRouter(s2, cl, false), http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusOK {
		t.Fatalf("an approved provisional OFF closes: %d %s", rr.Code, rr.Body.String())
	}
}

func pc05bSubOff(s *stubStore) {
	future := time.Now().Add(time.Hour)
	pc05bApproved(s, "m-sub-off", domain.GateSubledgerControl, "", domain.GateModeOff, 1, &future)
}

func pc05bFinBlocked(body string) bool {
	return strings.Contains(body, "financial_controls: 1 mandatory control(s) not certified") && !strings.Contains(body, "subledger_control")
}

// The subledger gate follows its own mode: OBSERVE records what AR/AP vs GL would block, the financial gate stays enforced.
func TestPC05b_SubledgerGateFollowsItsOwnMode(t *testing.T) {
	future := time.Now().Add(time.Hour)
	s := gateStore()
	pc05bApproved(s, "m-sub", domain.GateSubledgerControl, "", domain.GateModeObserve, 1, &future)
	cl := &stubClients{closeGate: &domain.CloseGateResponse{Open: true, Configured: true}}
	r := pc05bRouter(s, cl, false)
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusOK {
		t.Fatalf("subledger OBSERVE must not block: %d %s", rr.Code, rr.Body.String())
	}
	rel := pc05bReliance(t, s)
	if rel.SubledgerControlGate != "observe" || rel.FinancialControlGate != "enforce" || len(rel.ObservedIssues) == 0 || cl.closeGateCalls != 1 {
		t.Fatalf("reliance: %+v", rel)
	}
	for _, o := range rel.ObservedIssues {
		if !strings.HasPrefix(o, "subledger_control") {
			t.Fatalf("observed: %v", rel.ObservedIssues)
		}
	}
	// With no subledger mode the same close is blocked by the subledger gate (default deny).
	s2 := gateStore()
	if rr := doReq(pc05bRouter(s2, cl, false), http.MethodPost, "/v1/close/periods/fp-open/lock", nil, "principal-1"); rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "subledger_control") {
		t.Fatalf("default deny subledger: %d %s", rr.Code, rr.Body.String())
	}
}

// In ENV=local each gate with no recorded mode keeps its own deployment setting.
func TestPC05b_LocalDefaultsArePerGate(t *testing.T) {
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(gateStore(), &stubAuthZ{}, &stubClients{}, testSigningKey, zap.NewNop()).
		SetCloseGateEnforced(true).SetSubledgerControlGateEnforced(false).SetCloseGateModes(true, false, false))
	rr := doReq(r, http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1", nil, "viewer-1")
	var out struct {
		Gates []struct{ Gate, Mode, Source string } `json:"gates"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	got := map[string]string{}
	for _, g := range out.Gates {
		got[g.Gate] = g.Mode
	}
	if rr.Code != http.StatusOK || got[domain.GateFinancialControl] != domain.GateModeEnforce || got[domain.GateSubledgerControl] != domain.GateModeOff {
		t.Fatalf("local defaults: %d %s", rr.Code, rr.Body.String())
	}
}

// Request -> approve through the HTTP edge: validation, provisional rule, change control, maker-checker, idempotency.
func TestPC05b_RequestAndApprove(t *testing.T) {
	s := gateStore()
	r := pc05bRouter(s, &stubClients{}, false)
	post := func(path string, body any, principal, key string) (int, map[string]any) {
		rr := doReqIfMatch(r, http.MethodPost, path, body, principal, testTenantID, key, "")
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	for _, c := range []struct {
		name string
		body map[string]any
		code int
		err  string
	}{
		{"no reason", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE"}, 400, "missing_fields"},
		{"unknown gate", map[string]any{"legal_entity_id": "le-1", "gate": "BANK", "mode": "ENFORCE", "reason": "r"}, 400, "invalid_gate_mode"},
		{"unknown mode", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "AUDIT", "reason": "r"}, 400, "invalid_gate_mode"},
		{"provisional enforce", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE", "reason": "r", "provisional_until": future}, 400, "invalid_gate_mode"},
		{"observe without expiry", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "OBSERVE", "reason": "r"}, 422, "provisional_required"},
		{"observe expiry past", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "OBSERVE", "reason": "r", "provisional_until": "2020-01-01T00:00:00Z"}, 422, "provisional_required"},
		{"observe without change control", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "OBSERVE", "reason": "r", "provisional_until": future}, 422, "change_control_required"},
	} {
		if code, out := post("/v1/close/gate-modes", c.body, "controller-1", "k-"+c.name); code != c.code || out["error_code"] != c.err {
			t.Errorf("%s: %d %v", c.name, code, out)
		}
	}

	body := map[string]any{"legal_entity_id": "le-1", "gate": "financial_control", "mode": "observe", "reason": "dry run before enforce",
		"provisional_until": future, "change_control_ref": "CHG-1234"}
	code, out := post("/v1/close/gate-modes", body, "controller-1", "k-req")
	if code != http.StatusAccepted || out["status"] != "PENDING_APPROVAL" || out["version"] != float64(1) || out["gate"] != "FINANCIAL_CONTROL" {
		t.Fatalf("request: %d %v", code, out)
	}
	id, _ := out["mode_id"].(string)
	if c2, o2 := post("/v1/close/gate-modes", body, "controller-1", "k-req"); c2 != http.StatusAccepted || o2["mode_id"] != id {
		t.Fatalf("replay: %d %v", c2, o2)
	}
	if c2, _ := post("/v1/close/gate-modes", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE", "reason": "other"}, "controller-1", "k-req"); c2 != http.StatusConflict {
		t.Fatalf("same key, other body: %d", c2)
	}
	other := map[string]any{}
	for k, v := range body {
		other[k] = v
	}
	other["change_control_ref"] = "CHG-9999"
	if c2, _ := post("/v1/close/gate-modes", other, "controller-1", "k-req"); c2 != http.StatusConflict {
		t.Fatalf("same key, other change control: %d", c2)
	}
	if c2, o2 := post("/v1/close/gate-modes", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE", "reason": "other"}, "controller-2", "k-other"); c2 != http.StatusConflict || o2["error_code"] != "close_gate_mode_pending" {
		t.Fatalf("second pending: %d %v", c2, o2)
	}
	if c2, o2 := post("/v1/close/gate-modes/"+id+"/approve", nil, "controller-1", "k-self"); c2 != http.StatusForbidden || o2["error_code"] != "self_approval_forbidden" {
		t.Fatalf("self approval: %d %v", c2, o2)
	}
	if c2, o2 := post("/v1/close/gate-modes/"+id+"/approve", nil, "finance-controls-1", "k-approve"); c2 != http.StatusOK || o2["status"] != "APPROVED" {
		t.Fatalf("approve: %d %v", c2, o2)
	}
	if c2, o2 := post("/v1/close/gate-modes/"+id+"/reject", map[string]any{"reason": "late"}, "finance-controls-2", "k-late"); c2 != http.StatusConflict || o2["error_code"] != "close_gate_mode_not_pending" {
		t.Fatalf("decide twice: %d %v", c2, o2)
	}
	if c2, o2 := post("/v1/close/gate-modes/nope/approve", nil, "finance-controls-1", "k-404"); c2 != http.StatusNotFound || o2["error_code"] != "close_gate_mode_not_found" {
		t.Fatalf("unknown: %d %v", c2, o2)
	}
	if c2, o2 := post("/v1/close/gate-modes/"+id+"/reject", nil, "finance-controls-1", "k-noreason"); c2 != http.StatusBadRequest || o2["error_code"] != "missing_fields" {
		t.Fatalf("reject without reason: %d %v", c2, o2)
	}
	// Back to ENFORCE is a strengthening: no change control needed; it is version 2.
	code, out = post("/v1/close/gate-modes", map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE", "reason": "dry run reconciled"}, "controller-1", "k-enf")
	if code != http.StatusAccepted || out["version"] != float64(2) {
		t.Fatalf("strengthen: %d %v", code, out)
	}
	rr := doReq(r, http.MethodGet, "/v1/close/gate-modes?legal_entity_id=le-1", nil, "viewer-1")
	var list []domain.GateModeSetting
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &list) != nil || len(list) != 2 {
		t.Fatalf("history: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(r, http.MethodGet, "/v1/close/gate-modes", nil, "viewer-1"); rr.Code != http.StatusBadRequest {
		t.Fatalf("list without entity: %d", rr.Code)
	}
}

// Each endpoint checks its own permission against the entity.
func TestPC05b_Permissions(t *testing.T) {
	s := gateStore()
	future := time.Now().Add(time.Hour)
	pc05bApproved(s, "m-1", domain.GateFinancialControl, "", domain.GateModeOff, 1, &future)
	s.closeGateModes["m-1"].Status = domain.AmendmentStatusPendingApproval
	az := &stubAuthZ{err: domain.ErrAuthorizationDenied}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, az, &stubClients{}, testSigningKey, zap.NewNop()).SetCloseGateModes(false, false, false))
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/close/gate-modes"},
		{http.MethodPost, "/v1/close/gate-modes/m-1/approve"},
		{http.MethodGet, "/v1/close/gate-modes?legal_entity_id=le-1"},
		{http.MethodGet, "/v1/close/gate-modes/effective?legal_entity_id=le-1"},
	} {
		body := map[string]any{"legal_entity_id": "le-1", "gate": "FINANCIAL_CONTROL", "mode": "ENFORCE", "reason": "r"}
		rr := doReqIfMatch(r, c.method, c.path, body, "someone", testTenantID, "k-"+c.path, "")
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
	}
}
