package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	"zoiko.io/intercompany-accounting-svc/internal/handler"
	"zoiko.io/intercompany-accounting-svc/internal/ledger"
	"zoiko.io/intercompany-accounting-svc/internal/middleware"
)

// ── TR-05d2 stubs ────────────────────────────────────────────────────────────

type stubCorrections struct {
	byID      map[string]*domain.IntercompanyCorrection
	openErr   error
	legErr    error
	openCalls int
	legCalls  int
	lastLeg   *domain.CorrectionLeg
	lastOpen  *domain.IntercompanyCorrection
}

func newStubCorrections() *stubCorrections {
	return &stubCorrections{byID: map[string]*domain.IntercompanyCorrection{}}
}

func (s *stubCorrections) OpenCorrection(_ context.Context, c *domain.IntercompanyCorrection, actorID, _ string) (*domain.IntercompanyCorrection, bool, error) {
	s.openCalls++
	s.lastOpen = c
	if s.openErr != nil {
		return nil, false, s.openErr
	}
	for _, e := range s.byID {
		if e.CorrectionRef == c.CorrectionRef {
			if !e.SameContent(c) {
				return nil, false, domain.ErrCorrectionRefConflict
			}
			return e, false, nil
		}
	}
	cp := *c
	cp.CorrectionID = uuid.NewString()
	cp.CreatedByPrincipalID = actorID
	cp.Derive()
	s.byID[cp.CorrectionID] = &cp
	return &cp, true, nil
}

func (s *stubCorrections) RecordCorrectionLeg(_ context.Context, id string, leg *domain.CorrectionLeg, actorID, _ string) (*domain.IntercompanyCorrection, bool, error) {
	s.legCalls++
	s.lastLeg = leg
	if s.legErr != nil {
		return nil, false, s.legErr
	}
	c, ok := s.byID[id]
	if !ok {
		return nil, false, domain.ErrCorrectionNotFound
	}
	l := *leg
	l.RecordedByPrincipalID = actorID
	c.Legs = append(c.Legs, l)
	c.Derive()
	return c, true, nil
}

func (s *stubCorrections) GetCorrection(_ context.Context, id string) (*domain.IntercompanyCorrection, error) {
	c, ok := s.byID[id]
	if !ok {
		return nil, domain.ErrCorrectionNotFound
	}
	cp := *c
	cp.Legs = append([]domain.CorrectionLeg(nil), c.Legs...)
	cp.Derive()
	return &cp, nil
}

func (s *stubCorrections) ListEntryCorrections(_ context.Context, entryID string) (*domain.EntryCorrections, error) {
	out := &domain.EntryCorrections{IntercompanyEntryID: entryID, Amount: "1000", CounterpartyAmount: "1000", Corrections: []domain.IntercompanyCorrection{}}
	for _, c := range s.byID {
		if c.IntercompanyEntryID == entryID {
			out.Corrections = append(out.Corrections, *c)
		}
	}
	return out, out.Residuals()
}

func (s *stubCorrections) ListCorrections(_ context.Context, _, _ string) ([]domain.IntercompanyCorrection, bool, error) {
	out := []domain.IntercompanyCorrection{}
	for _, c := range s.byID {
		out = append(out, *c)
	}
	return out, false, nil
}

var _ handler.CorrectionStore = (*stubCorrections)(nil)

// authzByEntity denies the entities in deny and records every check.
type authzByEntity struct {
	deny   map[string]bool
	err    error
	checks []string
}

func (a *authzByEntity) CheckAllowed(_ context.Context, principal, entity, action string) error {
	a.checks = append(a.checks, principal+"|"+entity+"|"+action)
	if a.err != nil {
		return a.err
	}
	if a.deny[entity] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// journalsLedger answers GetJournal from a map, and counts calls.
type journalsLedger struct {
	journals map[string]*ledger.JournalDetail
	err      error
	calls    int
}

func (l *journalsLedger) GetJournal(_ context.Context, _, id string) (*ledger.JournalDetail, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	j, ok := l.journals[id]
	if !ok {
		return nil, domain.ErrEntryNotFound
	}
	return j, nil
}

type tr05d2Fixture struct {
	store       *stubStoreReal
	corrections *stubCorrections
	authz       *authzByEntity
	ledger      *journalsLedger
	router      chi.Router
	entry       *domain.IntercompanyEntry
	correction  *domain.IntercompanyCorrection
	sourceJ     string
	targetJ     string
	corrJ       string
}

// newTR05d2Fixture: pair le-us → le-uk, 1000 USD, source journal booked
// (receivable Dr 1000), and a correction of 400 opened. The source
// correction journal is the directive's example: Dr cash 390, Dr fee 10,
// Cr intercompany receivable 400.
func newTR05d2Fixture(t *testing.T) *tr05d2Fixture {
	t.Helper()
	f := &tr05d2Fixture{
		store: newStubStoreReal(), corrections: newStubCorrections(), authz: &authzByEntity{deny: map[string]bool{}},
		sourceJ: uuid.NewString(), targetJ: uuid.NewString(), corrJ: uuid.NewString(),
	}
	f.entry = &domain.IntercompanyEntry{
		IntercompanyEntryID: uuid.NewString(), TenantID: "tenant-abc", SourceLegalEntityID: "le-us", TargetLegalEntityID: "le-uk",
		SourceJournalID: f.sourceJ, Amount: "1000", CurrencyCode: "USD", CounterpartyAmount: "1000", CounterpartyCurrencyCode: "USD",
		MatchStatus: domain.MatchStatusUnmatched, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	f.store.entries[f.entry.IntercompanyEntryID] = f.entry
	f.correction = &domain.IntercompanyCorrection{
		CorrectionID: uuid.NewString(), IntercompanyEntryID: f.entry.IntercompanyEntryID, CorrectionRef: "treasury-return:r1",
		SourceLegalEntityID: "le-us", TargetLegalEntityID: "le-uk",
		Principal: "400", CurrencyCode: "USD", CounterpartyPrincipal: "400", CounterpartyCurrencyCode: "USD", Reason: "returned", EvidenceRef: "ev",
	}
	f.correction.Derive()
	f.corrections.byID[f.correction.CorrectionID] = f.correction
	sj := f.sourceJ
	f.ledger = &journalsLedger{journals: map[string]*ledger.JournalDetail{
		f.sourceJ: {JournalID: f.sourceJ, LegalEntityID: "le-us", Status: "FINALIZED", CurrencyCode: "USD", Lines: []ledger.JournalLine{
			{AccountCode: "1300", DebitAmount: "1000", IsIntercompanyAccount: true}, {AccountCode: "1000", CreditAmount: "1000"}}},
		f.corrJ: {JournalID: f.corrJ, LegalEntityID: "le-us", Status: "FINALIZED", CurrencyCode: "USD", CorrectionOfJournalID: &sj, Lines: []ledger.JournalLine{
			{AccountCode: "1000", DebitAmount: "390"}, {AccountCode: "6800", DebitAmount: "10"},
			{AccountCode: "1300", CreditAmount: "400", IsIntercompanyAccount: true}}},
	}}
	f.router = tr05d2Router(f.store, f.authz, f.ledger, f.corrections)
	return f
}

func tr05d2Router(s *stubStoreReal, authz handler.AuthZClient, l handler.LedgerClient, c handler.CorrectionStore) chi.Router {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(middleware.WithTenant(req.Context(), "tenant-abc")))
		})
	})
	h := handler.New(s, authz, l, zap.NewNop())
	if c != nil {
		h.WithCorrections(c)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func tr05d2Do(r chi.Router, method, path string, body any, principal string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func errCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	code, _ := body["error_code"].(string)
	return code
}

// ── OpenCorrection ───────────────────────────────────────────────────────────

func TestTR05d2OpenCorrection(t *testing.T) {
	f := newTR05d2Fixture(t)
	path := "/v1/intercompany/entries/" + f.entry.IntercompanyEntryID + "/corrections"
	body := map[string]any{"correction_ref": "treasury-return:r2", "principal": "250.5", "reason": "partial return", "evidence_ref": "bnk07:e2"}

	if rr := tr05d2Do(f.router, http.MethodPost, path, body, ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/entries/not-a-uuid/corrections", body, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("bad id: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/entries/"+uuid.NewString()+"/corrections", body, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("missing pair: %d", rr.Code)
	}

	f.authz.deny["le-us"] = true
	if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != "p1|le-us|INTERCOMPANY_ENTRY_CORRECT" {
		t.Fatalf("authz check %q", last)
	}
	f.authz.deny = map[string]bool{}
	f.authz.err = domain.ErrAuthzServiceUnavailable
	if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("authz down: %d", rr.Code)
	}
	f.authz.err = nil
	if f.corrections.openCalls != 0 {
		t.Fatal("store reached before authorization")
	}

	bad := map[string]any{"correction_ref": "x", "principal": "0", "reason": "r", "evidence_ref": "e"}
	if rr := tr05d2Do(f.router, http.MethodPost, path, bad, "p1"); rr.Code != http.StatusBadRequest || errCode(t, rr) != "invalid_correction" {
		t.Fatalf("invalid: %d %s", rr.Code, rr.Body)
	}
	if rr := tr05d2Do(f.router, http.MethodPost, path, "not an object", "p1"); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad json: %d", rr.Code)
	}

	rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", rr.Code, rr.Body)
	}
	var got domain.IntercompanyCorrection
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Status != domain.CorrectionStatusIncomplete || got.Principal != "250.5" || got.CounterpartyPrincipal != "250.5" || len(got.MissingLegs) != 2 {
		t.Fatalf("opened %+v", got)
	}
	if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("replay: %d", rr.Code)
	}
	body["reason"] = "something else"
	if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != http.StatusConflict || errCode(t, rr) != "correction_ref_conflict" {
		t.Fatalf("ref conflict: %d %s", rr.Code, rr.Body)
	}

	for err, want := range map[error]int{
		domain.ErrCorrectionExceedsPrincipal: http.StatusUnprocessableEntity,
		domain.ErrCorrectionPairChanged:      http.StatusConflict,
		domain.ErrEntryNotFound:              http.StatusNotFound,
		errors.New("db down"):                http.StatusServiceUnavailable,
	} {
		f.corrections.openErr = err
		body["correction_ref"] = uuid.NewString()
		if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != want {
			t.Errorf("%v: got %d want %d", err, rr.Code, want)
		}
	}
}

// ── RecordCorrectionLeg ──────────────────────────────────────────────────────

func TestTR05d2RecordLegVerifiesTheGLJournal(t *testing.T) {
	f := newTR05d2Fixture(t)
	path := "/v1/intercompany/corrections/" + f.correction.CorrectionID + "/legs"
	// Upper-case on the wire: recorded canonical.
	body := map[string]any{"leg": "source", "correction_journal_id": strings.ToUpper(f.corrJ), "evidence_ref": "bnk07:e1"}

	rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("record: %d %s", rr.Code, rr.Body)
	}
	l := f.corrections.lastLeg
	if l.Leg != "source" || l.LegalEntityID != "le-us" || l.OriginalJournalID != f.sourceJ || l.CorrectionJournalID != f.corrJ ||
		l.Amount != "400" || l.CurrencyCode != "USD" || l.EvidenceRef != "bnk07:e1" {
		t.Fatalf("leg passed to store %+v", l)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != "p1|le-us|INTERCOMPANY_ENTRY_CORRECT" {
		t.Fatalf("authz %q", last)
	}

	// Replay answers without general-ledger-svc.
	f.ledger.err = domain.ErrGLServiceUnavailable
	calls := f.ledger.calls
	if rr := tr05d2Do(f.router, http.MethodPost, path, body, "p1"); rr.Code != http.StatusOK || f.ledger.calls != calls {
		t.Fatalf("replay: %d, ledger calls %d→%d", rr.Code, calls, f.ledger.calls)
	}
	other := map[string]any{"leg": "source", "correction_journal_id": uuid.NewString(), "evidence_ref": "bnk07:e1"}
	if rr := tr05d2Do(f.router, http.MethodPost, path, other, "p1"); rr.Code != http.StatusConflict || errCode(t, rr) != "correction_leg_conflict" {
		t.Fatalf("conflict: %d %s", rr.Code, rr.Body)
	}
	diffEvidence := map[string]any{"leg": "source", "correction_journal_id": f.corrJ, "evidence_ref": "other"}
	if rr := tr05d2Do(f.router, http.MethodPost, path, diffEvidence, "p1"); rr.Code != http.StatusConflict {
		t.Fatalf("evidence conflict: %d", rr.Code)
	}
}

func TestTR05d2RecordLegRefusesInvalidJournals(t *testing.T) {
	type mutate func(f *tr05d2Fixture)
	cj := func(f *tr05d2Fixture) *ledger.JournalDetail { return f.ledger.journals[f.corrJ] }
	cases := map[string]mutate{
		"journal missing":  func(f *tr05d2Fixture) { delete(f.ledger.journals, f.corrJ) },
		"other entity":     func(f *tr05d2Fixture) { cj(f).LegalEntityID = "le-uk" },
		"not finalized":    func(f *tr05d2Fixture) { cj(f).Status = "DRAFT" },
		"other currency":   func(f *tr05d2Fixture) { cj(f).CurrencyCode = "EUR" },
		"no currency":      func(f *tr05d2Fixture) { cj(f).CurrencyCode = "XXX" },
		"not a correction": func(f *tr05d2Fixture) { cj(f).CorrectionOfJournalID = nil },
		"corrects another": func(f *tr05d2Fixture) { o := uuid.NewString(); cj(f).CorrectionOfJournalID = &o },
		"original missing": func(f *tr05d2Fixture) { delete(f.ledger.journals, f.sourceJ) },
		"no ic lines":      func(f *tr05d2Fixture) { cj(f).Lines[2].IsIntercompanyAccount = false },
		"same direction": func(f *tr05d2Fixture) {
			cj(f).Lines[2] = ledger.JournalLine{DebitAmount: "400", IsIntercompanyAccount: true}
		},
		"short by 0.0001":    func(f *tr05d2Fixture) { cj(f).Lines[2].CreditAmount = "399.9999" },
		"over by 0.0001":     func(f *tr05d2Fixture) { cj(f).Lines[2].CreditAmount = "400.0001" },
		"original has no ic": func(f *tr05d2Fixture) { f.ledger.journals[f.sourceJ].Lines[0].IsIntercompanyAccount = false },
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			f := newTR05d2Fixture(t)
			m(f)
			rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs",
				map[string]any{"leg": "source", "correction_journal_id": f.corrJ, "evidence_ref": "ev"}, "p1")
			if rr.Code != http.StatusUnprocessableEntity || errCode(t, rr) != "correction_journal_invalid" {
				t.Fatalf("got %d %s", rr.Code, rr.Body)
			}
			if f.corrections.legCalls != 0 {
				t.Fatal("an invalid journal reached the store")
			}
		})
	}
}

func TestTR05d2RecordLegEdges(t *testing.T) {
	f := newTR05d2Fixture(t)
	path := "/v1/intercompany/corrections/" + f.correction.CorrectionID + "/legs"

	// The receiver has booked nothing: its leg cannot be corrected yet.
	if rr := tr05d2Do(f.router, http.MethodPost, path, map[string]any{"leg": "target", "correction_journal_id": uuid.NewString(), "evidence_ref": "ev"}, "p1"); rr.Code != http.StatusConflict || errCode(t, rr) != "target_not_booked" {
		t.Fatalf("target not booked: %d %s", rr.Code, rr.Body)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != "p1|le-uk|INTERCOMPANY_ENTRY_CORRECT" {
		t.Fatalf("target leg authorized on %q", last)
	}
	for name, b := range map[string]map[string]any{
		"leg":      {"leg": "SOURCE", "correction_journal_id": f.corrJ, "evidence_ref": "ev"},
		"journal":  {"leg": "source", "correction_journal_id": "j-1", "evidence_ref": "ev"},
		"evidence": {"leg": "source", "correction_journal_id": f.corrJ},
	} {
		if rr := tr05d2Do(f.router, http.MethodPost, path, b, "p1"); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, rr.Code)
		}
	}
	ok := map[string]any{"leg": "source", "correction_journal_id": f.corrJ, "evidence_ref": "ev"}
	if rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/corrections/"+uuid.NewString()+"/legs", ok, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown correction: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodPost, path, ok, ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d", rr.Code)
	}
	f.authz.deny["le-us"] = true
	if rr := tr05d2Do(f.router, http.MethodPost, path, ok, "p1"); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
	f.authz.deny = map[string]bool{}
	f.ledger.err = domain.ErrGLServiceUnavailable
	if rr := tr05d2Do(f.router, http.MethodPost, path, ok, "p1"); rr.Code != http.StatusServiceUnavailable || errCode(t, rr) != "gl_unavailable" {
		t.Fatalf("gl down: %d %s", rr.Code, rr.Body)
	}
	f.ledger.err = nil
	for err, want := range map[error]int{
		domain.ErrCorrectionJournalInUse: http.StatusConflict,
		domain.ErrCorrectionPairChanged:  http.StatusConflict,
		domain.ErrCorrectionLegConflict:  http.StatusConflict,
		errors.New("db down"):            http.StatusServiceUnavailable,
	} {
		f.corrections.legErr = err
		if rr := tr05d2Do(f.router, http.MethodPost, path, ok, "p1"); rr.Code != want {
			t.Errorf("%v: %d want %d", err, rr.Code, want)
		}
	}
}

// The receiver's leg: payable credited 1000 originally, debited 400 back.
func TestTR05d2RecordTargetLegCompletes(t *testing.T) {
	f := newTR05d2Fixture(t)
	f.entry.TargetJournalID = &f.targetJ
	f.entry.MatchStatus = domain.MatchStatusClosed
	f.correction.Legs = []domain.CorrectionLeg{{Leg: "source", CorrectionJournalID: f.corrJ, EvidenceRef: "ev", Amount: "400"}}
	f.correction.Derive()
	tj, tcj := f.targetJ, uuid.NewString()
	f.ledger.journals[tj] = &ledger.JournalDetail{JournalID: tj, LegalEntityID: "le-uk", Status: "FINALIZED", CurrencyCode: "USD",
		Lines: []ledger.JournalLine{{DebitAmount: "1000"}, {CreditAmount: "1000", IsIntercompanyAccount: true}}}
	f.ledger.journals[tcj] = &ledger.JournalDetail{JournalID: tcj, LegalEntityID: "le-uk", Status: "FINALIZED", CurrencyCode: "USD", CorrectionOfJournalID: &tj,
		Lines: []ledger.JournalLine{{DebitAmount: "400", IsIntercompanyAccount: true}, {CreditAmount: "400"}}}

	rr := tr05d2Do(f.router, http.MethodPost, "/v1/intercompany/corrections/"+f.correction.CorrectionID+"/legs",
		map[string]any{"leg": "target", "correction_journal_id": tcj, "evidence_ref": "receiver-bank:e9"}, "p2")
	if rr.Code != http.StatusCreated {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	var got domain.IntercompanyCorrection
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Status != domain.CorrectionStatusComplete || f.corrections.lastLeg.LegalEntityID != "le-uk" || f.corrections.lastLeg.OriginalJournalID != tj {
		t.Fatalf("%+v / %+v", got, f.corrections.lastLeg)
	}
}

// ── reads ────────────────────────────────────────────────────────────────────

func TestTR05d2Reads(t *testing.T) {
	f := newTR05d2Fixture(t)
	entryPath := "/v1/intercompany/entries/" + f.entry.IntercompanyEntryID + "/corrections"

	// A principal who may view only the receiver still sees the pair's corrections.
	f.authz.deny["le-us"] = true
	rr := tr05d2Do(f.router, http.MethodGet, entryPath, nil, "p1")
	if rr.Code != http.StatusOK {
		t.Fatalf("target viewer: %d %s", rr.Code, rr.Body)
	}
	var ec domain.EntryCorrections
	_ = json.Unmarshal(rr.Body.Bytes(), &ec)
	if len(ec.Corrections) != 1 || ec.UncorrectedPrincipal != "600" || ec.IncompleteCount != 1 {
		t.Fatalf("%+v", ec)
	}
	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/"+f.correction.CorrectionID, nil, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("get: %d", rr.Code)
	}
	f.authz.deny["le-uk"] = true
	if rr := tr05d2Do(f.router, http.MethodGet, entryPath, nil, "p1"); rr.Code != http.StatusForbidden {
		t.Fatalf("neither side: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/"+f.correction.CorrectionID, nil, "p1"); rr.Code != http.StatusForbidden {
		t.Fatalf("get neither side: %d", rr.Code)
	}
	f.authz.deny = map[string]bool{}
	f.authz.err = domain.ErrAuthzServiceUnavailable
	if rr := tr05d2Do(f.router, http.MethodGet, entryPath, nil, "p1"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("authz down must fail closed: %d", rr.Code)
	}
	f.authz.err = nil

	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/"+uuid.NewString(), nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/", nil, "p1"); rr.Code != http.StatusBadRequest {
		t.Fatalf("queue without entity: %d", rr.Code)
	}
	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/?legal_entity_id=le-us&status=OPEN", nil, "p1"); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad status: %d", rr.Code)
	}
	rr = tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/?legal_entity_id=le-uk&status=INCOMPLETE", nil, "p1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), f.correction.CorrectionID) {
		t.Fatalf("queue: %d %s", rr.Code, rr.Body)
	}
	if last := f.authz.checks[len(f.authz.checks)-1]; last != "p1|le-uk|INTERCOMPANY_ENTRY_VIEW" {
		t.Fatalf("queue authz %q", last)
	}
	f.authz.deny["le-uk"] = true
	if rr := tr05d2Do(f.router, http.MethodGet, "/v1/intercompany/corrections/?legal_entity_id=le-uk", nil, "p1"); rr.Code != http.StatusForbidden {
		t.Fatalf("queue denied: %d", rr.Code)
	}
}

func TestTR05d2UnconfiguredAnswers503(t *testing.T) {
	f := newTR05d2Fixture(t)
	r := tr05d2Router(f.store, f.authz, f.ledger, nil)
	if rr := tr05d2Do(r, http.MethodGet, "/v1/intercompany/corrections/"+f.correction.CorrectionID, nil, "p1"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d", rr.Code)
	}
}
