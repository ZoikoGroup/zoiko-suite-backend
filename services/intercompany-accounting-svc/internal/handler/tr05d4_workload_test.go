package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	"zoiko.io/intercompany-accounting-svc/internal/handler"
	"zoiko.io/intercompany-accounting-svc/internal/workload"
)

// Tracker TR-05d4b (CTO directive ZS-FIN-CTO-003 Q12): what treasury-svc may do with its own identity, once the
// workload port (internal/workload, tested there over real mutual TLS) has admitted it. Here the port's outcome is
// put in the request context directly, as workload.Scope does.

const (
	icTreasuryPrincipal = "sa-treasury-abc"
	icTreasuryActor     = "person-who-pressed-correct"
)

func asTreasuryIC(r chi.Router, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Principal-Id", icTreasuryPrincipal)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req = req.WithContext(workload.WithCaller(req.Context(),
		workload.Caller{Workload: "treasury-svc", PrincipalID: icTreasuryPrincipal, TenantID: "tenant-abc"}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func icOpenBody(ref string) map[string]any {
	return map[string]any{"correction_ref": ref, "principal": "250", "reason": "transfer returned", "evidence_ref": "bnk07:e2",
		"accountable_actor_id": icTreasuryActor}
}

func icLegBody(f *tr05d2Fixture) map[string]any {
	return map[string]any{"leg": "source", "correction_journal_id": f.corrJ, "evidence_ref": "bnk07:e1", "accountable_actor_id": icTreasuryActor}
}

func TestTR05d4b_TreasuryCorrectsAPairAsItself(t *testing.T) {
	f := newTR05d2Fixture(t)
	open := asTreasuryIC(f.router, http.MethodPost, "/v1/intercompany/entries/"+f.entry.IntercompanyEntryID+"/corrections", icOpenBody("treasury-return:r2"))
	if open.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", open.Code, open.Body)
	}
	c := f.corrections.lastOpen
	if c.AccountableActorID != icTreasuryActor || c.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("opened: %+v", c)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != icTreasuryPrincipal+"|le-us|INTERCOMPANY_TREASURY_RETURN_CORRECT" {
		t.Fatalf("authz check %q", last)
	}

	leg := asTreasuryIC(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs", icLegBody(f))
	if leg.Code != http.StatusCreated {
		t.Fatalf("leg: %d %s", leg.Code, leg.Body)
	}
	l := f.corrections.lastLeg
	if l.AccountableActorID != icTreasuryActor || l.RecordedByWorkload != "treasury-svc" || l.CorrectionJournalID != f.corrJ {
		t.Fatalf("leg: %+v", l)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != icTreasuryPrincipal+"|le-us|INTERCOMPANY_TREASURY_RETURN_CORRECT" {
		t.Fatalf("leg authz check %q", last)
	}
	for _, chk := range f.authz.checks {
		if strings.HasSuffix(chk, "|INTERCOMPANY_ENTRY_CORRECT") {
			t.Fatalf("a workload is checked under its own narrow action, never the person's: %v", f.authz.checks)
		}
	}
	// A retried leg (a timeout on treasury's side) is the recorded one, still authorized.
	checks := len(f.authz.checks)
	if again := asTreasuryIC(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs", icLegBody(f)); again.Code != http.StatusOK ||
		len(f.authz.checks) != checks+1 || f.corrections.legCalls != 1 {
		t.Fatalf("replay: %d %s", again.Code, again.Body)
	}
}

func TestTR05d4b_EverythingElseATreasuryRequestAsksIsRefused(t *testing.T) {
	type tc struct {
		name   string
		open   bool // the open command; else the leg
		mutate func(*tr05d2Fixture, map[string]any)
		code   int
		errKey string
	}
	for _, c := range []tc{
		{"open: a ref outside its namespace", true, func(_ *tr05d2Fixture, b map[string]any) { b["correction_ref"] = "manual-fix-1" }, 403, "workload_source"},
		{"open: a look-alike ref", true, func(_ *tr05d2Fixture, b map[string]any) { b["correction_ref"] = "xtreasury-return:r" }, 403, "workload_source"},
		{"open: the bare prefix", true, func(_ *tr05d2Fixture, b map[string]any) { b["correction_ref"] = "treasury-return:" }, 403, "workload_source"},
		{"open: no accountable person", true, func(_ *tr05d2Fixture, b map[string]any) { delete(b, "accountable_actor_id") }, 400, "invalid_accountable_actor"},
		{"open: the workload named as the person", true, func(_ *tr05d2Fixture, b map[string]any) { b["accountable_actor_id"] = icTreasuryPrincipal }, 400, "invalid_accountable_actor"},
		{"open: a padded person", true, func(_ *tr05d2Fixture, b map[string]any) { b["accountable_actor_id"] = icTreasuryActor + " " }, 400, "invalid_accountable_actor"},
		{"open: a person id over 255 characters", true, func(_ *tr05d2Fixture, b map[string]any) { b["accountable_actor_id"] = strings.Repeat("p", 256) }, 400, "invalid_accountable_actor"},
		{"open: no grant on the source entity", true, func(f *tr05d2Fixture, _ map[string]any) { f.authz.deny["le-us"] = true }, 403, ""},
		{"open: authorization unavailable", true, func(f *tr05d2Fixture, _ map[string]any) { f.authz.err = domain.ErrAuthzServiceUnavailable }, 503, ""},
		{"leg: of a correction outside its namespace", false, func(f *tr05d2Fixture, _ map[string]any) { f.correction.CorrectionRef = "manual-fix-2" }, 403, "workload_source"},
		{"leg: no accountable person", false, func(_ *tr05d2Fixture, b map[string]any) { b["accountable_actor_id"] = "" }, 400, "invalid_accountable_actor"},
		{"leg: the workload named as the person", false, func(_ *tr05d2Fixture, b map[string]any) { b["accountable_actor_id"] = icTreasuryPrincipal }, 400, "invalid_accountable_actor"},
		{"leg: no grant on the leg's entity", false, func(f *tr05d2Fixture, _ map[string]any) { f.authz.deny["le-us"] = true }, 403, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTR05d2Fixture(t)
			path, body := "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs", icLegBody(f)
			if c.open {
				path, body = "/v1/intercompany/entries/"+f.entry.IntercompanyEntryID+"/corrections", icOpenBody("treasury-return:r3")
			}
			c.mutate(f, body)
			rr := asTreasuryIC(f.router, http.MethodPost, path, body)
			if rr.Code != c.code || (c.errKey != "" && errCode(t, rr) != c.errKey) {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, rr.Code, rr.Body)
			}
			if f.corrections.openCalls != 0 || f.corrections.legCalls != 0 || f.ledger.calls != 0 {
				t.Fatal("a refused request reaches neither the store nor general-ledger-svc")
			}
		})
	}
}

func TestTR05d4b_APersonIsTheirOwnAccountableActor(t *testing.T) {
	f := newTR05d2Fixture(t)
	path := "/v1/intercompany/entries/" + f.entry.IntercompanyEntryID + "/corrections"
	someoneElse := icOpenBody("treasury-return:p1")
	if rr := tr05d2Do(f.router, http.MethodPost, path, someoneElse, "controller-1"); rr.Code != http.StatusBadRequest || errCode(t, rr) != "invalid_accountable_actor" {
		t.Fatalf("a person naming someone else: %d %s", rr.Code, rr.Body)
	}
	self := icOpenBody("treasury-return:p2")
	self["accountable_actor_id"] = "controller-1"
	if rr := tr05d2Do(f.router, http.MethodPost, path, self, "controller-1"); rr.Code != http.StatusCreated {
		t.Fatalf("a person naming themself: %d %s", rr.Code, rr.Body)
	}
	if c := f.corrections.lastOpen; c.AccountableActorID != "controller-1" || c.CreatedByWorkload != "" {
		t.Fatalf("opened: %+v", c)
	}
	// A person may correct under any ref, and names nobody.
	nobody := icOpenBody("manual-fix-3")
	delete(nobody, "accountable_actor_id")
	if rr := tr05d2Do(f.router, http.MethodPost, path, nobody, "controller-2"); rr.Code != http.StatusCreated {
		t.Fatalf("a person naming nobody: %d %s", rr.Code, rr.Body)
	}
	if c := f.corrections.lastOpen; c.AccountableActorID != "controller-2" || c.CreatedByWorkload != "" {
		t.Fatalf("opened: %+v", c)
	}
	leg := icLegBody(f)
	if rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs", leg, "controller-3"); rr.Code != http.StatusBadRequest {
		t.Fatalf("a person's leg naming someone else: %d %s", rr.Code, rr.Body)
	}
	delete(leg, "accountable_actor_id")
	if rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs", leg, "controller-3"); rr.Code != http.StatusCreated {
		t.Fatalf("a person's leg: %d %s", rr.Code, rr.Body)
	}
	if l := f.corrections.lastLeg; l.AccountableActorID != "controller-3" || l.RecordedByWorkload != "" {
		t.Fatalf("leg: %+v", l)
	}
	for _, chk := range f.authz.checks {
		if strings.HasSuffix(chk, "|INTERCOMPANY_TREASURY_RETURN_CORRECT") {
			t.Fatalf("a person is checked as before: %v", f.authz.checks)
		}
	}
}

// The workload port admits treasury-svc to the commands it calls and nothing else (TR-05b1 adds creating a pair).
func TestTR05d4b_TreasuryRoutes(t *testing.T) {
	routes := handler.WorkloadRoutes()
	if len(routes) != 1 || len(routes["treasury-svc"]) != 3 {
		t.Fatalf("routes: %v", routes)
	}
	admits := func(method, path string) bool {
		for _, rt := range routes["treasury-svc"] {
			if rt.Method == method && rt.Path.MatchString(path) {
				return true
			}
		}
		return false
	}
	for _, ok := range [][2]string{{"POST", "/v1/intercompany/entries/e-1/corrections"}, {"POST", "/v1/intercompany/corrections/c-1/legs"},
		{"POST", "/v1/intercompany/entries"}} {
		if !admits(ok[0], ok[1]) {
			t.Fatalf("%s %s is treasury's", ok[0], ok[1])
		}
	}
	for _, no := range [][2]string{{"GET", "/v1/intercompany/entries/e-1/corrections"}, {"GET", "/v1/intercompany/entries"},
		{"POST", "/v1/intercompany/entries/"}, {"POST", "/v1/intercompany/entriesx"},
		{"POST", "/v1/intercompany/entries/e-1/match"}, {"GET", "/v1/intercompany/corrections"}, {"GET", "/v1/intercompany/corrections/c-1"},
		{"POST", "/v1/intercompany/corrections/c-1/legs/x"}, {"POST", "/v1/intercompany/entries/e-1/x/corrections"}} {
		if admits(no[0], no[1]) {
			t.Fatalf("%s %s is not treasury's", no[0], no[1])
		}
	}
}
