package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/boardresolutions"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// fakeShares overrides only what a test needs; any other call panics on the nil embedded interface, which makes
// an unexpected store call fail loudly.
type fakeShares struct {
	store.ShareRegisterStore
	created  *domain.ShareTransaction
	approveE error
	effectE  error
	snapE    error
	txn      *domain.ShareTransaction
	snaps    []domain.OwnershipSnapshot
	drafts   []store.EventDraft
}

func (f *fakeShares) CreateShareTransaction(_ context.Context, t *domain.ShareTransaction) error {
	t.TxnID = "stx-1"
	f.created = t
	return nil
}
func (f *fakeShares) GetShareTransaction(_ context.Context, _ string) (*domain.ShareTransaction, error) {
	if f.txn == nil {
		return nil, domain.ErrShareTxnNotFound
	}
	return f.txn, nil
}
func (f *fakeShares) ApproveShareTransaction(_ context.Context, _, _ string) (*domain.ShareTransaction, error) {
	return f.txn, f.approveE
}
func (f *fakeShares) EffectShareTransaction(ctx context.Context, _, _ string) (*domain.ShareTransaction, error) {
	if f.effectE != nil {
		return nil, f.effectE
	}
	// Like the Postgres store, ask what the caller attached for the transaction and for the snapshots it made stale.
	f.drafts = append(store.Drafts(ctx, f.txn), store.Drafts(ctx, store.StaleSnapshots{Txn: f.txn, Snapshots: f.snaps})...)
	return f.txn, nil
}
func (f *fakeShares) CertifySnapshot(_ context.Context, _, _, _ string) (*domain.OwnershipSnapshot, error) {
	return nil, f.snapE
}
func (f *fakeShares) ListSnapshots(_ context.Context, _ string) ([]domain.OwnershipSnapshot, error) {
	return f.snaps, nil
}
func (f *fakeShares) CapTable(_ context.Context, entity, asOf string) (*domain.CapTable, error) {
	return &domain.CapTable{LegalEntityID: entity, AsOf: asOf, HolderIdentity: "UNVERIFIED", Classes: []domain.ClassCapTable{
		{ShareClassID: "c1", ClassCode: "ORD", Holders: []domain.HolderPosition{{HolderID: "alice", Quantity: 7, Percent: 70}}},
	}}, nil
}

// recordingAuthz records the actions asked for and denies the ones listed.
type recordingAuthz struct {
	asked []string
	deny  map[string]bool
}

func (a *recordingAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	a.asked = append(a.asked, action)
	if a.deny[action] {
		return authz.ErrAuthorizationDenied
	}
	return nil
}

func shareRouter(fs *fakeShares, az *recordingAuthz, rv ResolutionVerifier) http.Handler {
	logger := zap.NewNop()
	base := New(newStubStore(), az, &stubEvidenceReq{}, rv, logger)
	r := chi.NewRouter()
	RegisterShareRegisterRoutes(r, NewShareRegister(base, fs))
	return r
}

func do(h http.Handler, method, path string, body interface{}) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, buildRequest(method, path, body))
	return rr
}

func validIssue() map[string]interface{} {
	return map[string]interface{}{"legal_entity_id": "le-1", "share_class_id": "c1", "txn_type": "ISSUE", "quantity": 100,
		"to_holder_id": "alice", "effective_date": "2026-01-10", "resolution_id": "res-1"}
}

func TestProposeShareTransaction_RequiresTheRightAuthorityForEachType(t *testing.T) {
	cases := []struct {
		name string
		mut  func(m map[string]interface{})
		want int
	}{
		{"valid issue", func(m map[string]interface{}) {}, http.StatusCreated},
		{"issue without a resolution", func(m map[string]interface{}) { delete(m, "resolution_id") }, http.StatusBadRequest},
		{"issue with a from holder", func(m map[string]interface{}) { m["from_holder_id"] = "bob" }, http.StatusBadRequest},
		{"zero quantity", func(m map[string]interface{}) { m["quantity"] = 0 }, http.StatusBadRequest},
		{"bad date", func(m map[string]interface{}) { m["effective_date"] = "10/01/2026" }, http.StatusBadRequest},
		{"unknown type", func(m map[string]interface{}) { m["txn_type"] = "SPLIT" }, http.StatusBadRequest},
		{"transfer without instrument", func(m map[string]interface{}) {
			m["txn_type"], m["from_holder_id"] = "TRANSFER", "bob"
		}, http.StatusBadRequest},
		{"transfer to self", func(m map[string]interface{}) {
			m["txn_type"], m["from_holder_id"], m["instrument_ref"] = "TRANSFER", "alice", "i1"
		}, http.StatusBadRequest},
		{"valid transfer", func(m map[string]interface{}) {
			delete(m, "resolution_id")
			m["txn_type"], m["from_holder_id"], m["instrument_ref"] = "TRANSFER", "bob", "i1"
		}, http.StatusCreated},
		{"cancel without a resolution", func(m map[string]interface{}) {
			delete(m, "resolution_id")
			m["txn_type"], m["from_holder_id"] = "CANCEL", "alice"
			delete(m, "to_holder_id")
		}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeShares{}
			az := &recordingAuthz{}
			m := validIssue()
			tc.mut(m)
			rr := do(shareRouter(fs, az, &stubResolutions{}), "POST", "/v1/share-transactions", m)
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body)
			}
			if tc.want == http.StatusCreated && (fs.created == nil || fs.created.CreatedBy != "principal-test-01") {
				t.Fatalf("proposal not stored under the authenticated principal: %+v", fs.created)
			}
			if tc.want != http.StatusCreated && fs.created != nil {
				t.Fatal("a refused proposal was stored")
			}
		})
	}
}

func TestProposeShareTransaction_ChecksAuthorityAndResolution(t *testing.T) {
	// Denied by authorization-svc: nothing is stored.
	fs := &fakeShares{}
	az := &recordingAuthz{deny: map[string]bool{"SHARE_TRANSACTION_PROPOSE": true}}
	rr := do(shareRouter(fs, az, &stubResolutions{}), "POST", "/v1/share-transactions", validIssue())
	if rr.Code != http.StatusForbidden || fs.created != nil {
		t.Fatalf("denied propose: %d created=%v", rr.Code, fs.created)
	}
	// A resolution that is not PASSED is refused with 422.
	fs = &fakeShares{}
	rv := &stubResolutions{err: boardresolutions.ErrResolutionNotPassed}
	rr = do(shareRouter(fs, &recordingAuthz{}, rv), "POST", "/v1/share-transactions", validIssue())
	if rr.Code != http.StatusUnprocessableEntity || fs.created != nil {
		t.Fatalf("unpassed resolution: %d created=%v", rr.Code, fs.created)
	}
	if len(rv.called) != 1 || rv.called[0] != "res-1" {
		t.Fatalf("resolution lookups: %v", rv.called)
	}
	// board-resolutions-svc unreachable: fail closed.
	rv = &stubResolutions{err: errors.New("connection refused")}
	rr = do(shareRouter(&fakeShares{}, &recordingAuthz{}, rv), "POST", "/v1/share-transactions", validIssue())
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreachable resolutions: %d", rr.Code)
	}
}

func TestShareLifecycleSteps_UseTheirOwnActionsAndMapErrors(t *testing.T) {
	txn := &domain.ShareTransaction{TxnID: "stx-1", LegalEntityID: "le-1", TxnType: domain.ShareTxnIssue}
	fs := &fakeShares{txn: txn, approveE: domain.ErrSelfApprovalNotAllowed}
	az := &recordingAuthz{}
	h := shareRouter(fs, az, &stubResolutions{})

	if rr := do(h, "POST", "/v1/share-transactions/stx-1/approve", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("self approval: %d", rr.Code)
	}
	fs.approveE, fs.effectE = nil, domain.ErrShareRegisterInvariant
	if rr := do(h, "POST", "/v1/share-transactions/stx-1/approve", nil); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/share-transactions/stx-1/effect", nil); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invariant refusal should be 422: %d", rr.Code)
	}
	fs.effectE = domain.ErrShareTxnWrongStatus
	if rr := do(h, "POST", "/v1/share-transactions/stx-1/effect", nil); rr.Code != http.StatusConflict {
		t.Fatalf("wrong status should be 409: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/share-transactions/stx-1/register", map[string]string{}); rr.Code != http.StatusBadRequest {
		t.Fatalf("register without a reference: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/share-transactions/stx-1/reverse", map[string]string{"reason": " "}); rr.Code != http.StatusBadRequest {
		t.Fatalf("reverse without a reason: %d", rr.Code)
	}
	want := []string{"SHARE_TRANSACTION_APPROVE", "SHARE_TRANSACTION_APPROVE", "SHARE_TRANSACTION_EFFECT", "SHARE_TRANSACTION_EFFECT"}
	for i, a := range want {
		if i >= len(az.asked) || az.asked[i] != a {
			t.Fatalf("actions checked = %v, want prefix %v", az.asked, want)
		}
	}
	if rr := do(h, "GET", "/v1/share-transactions/missing", nil); rr.Code != http.StatusOK {
		t.Fatalf("existing txn read: %d", rr.Code)
	}
	fs.txn = nil
	if rr := do(h, "POST", "/v1/share-transactions/missing/approve", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown txn: %d", rr.Code)
	}
}

func TestShareReads_NeedEntityAndAuthorityAndPrincipal(t *testing.T) {
	fs := &fakeShares{}
	az := &recordingAuthz{}
	h := shareRouter(fs, az, &stubResolutions{})
	for _, p := range []string{"/v1/cap-table", "/v1/share-classes", "/v1/share-transactions", "/v1/ownership-snapshots",
		"/v1/holders/alice/position"} {
		if rr := do(h, "GET", p, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s without legal_entity_id: %d", p, rr.Code)
		}
	}
	if rr := do(h, "GET", "/v1/cap-table?legal_entity_id=le-1&as_of=yesterday", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad as_of: %d", rr.Code)
	}
	rr := httptest.NewRecorder()
	req := buildRequest("GET", "/v1/cap-table?legal_entity_id=le-1", nil)
	req.Header.Del("X-Principal-Id")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d", rr.Code)
	}
	az.deny = map[string]bool{"SHARE_REGISTER_READ": true}
	if rr := do(h, "GET", "/v1/cap-table?legal_entity_id=le-1", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("read without authority: %d", rr.Code)
	}
	az.deny = nil
	rr = do(h, "GET", "/v1/holders/alice/position?legal_entity_id=le-1&as_of=2026-06-30", nil)
	if rr.Code != http.StatusOK || !contains(rr.Body.String(), `"quantity":7`) || !contains(rr.Body.String(), `"UNVERIFIED"`) {
		t.Fatalf("holder position: %d %s", rr.Code, rr.Body)
	}
	if rr := do(h, "GET", "/v1/holders/nobody/position?legal_entity_id=le-1", nil); !contains(rr.Body.String(), `"positions":[]`) {
		t.Fatalf("unknown holder should have no positions: %s", rr.Body)
	}
}

func TestCertifySnapshot_UnreconciledIs422(t *testing.T) {
	fs := &fakeShares{snapE: domain.ErrShareRegisterUnreconciled}
	h := shareRouter(fs, &recordingAuthz{}, &stubResolutions{})
	if rr := do(h, "POST", "/v1/ownership-snapshots", map[string]string{"legal_entity_id": "le-1"}); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unreconciled certify: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/ownership-snapshots", map[string]string{}); rr.Code != http.StatusBadRequest {
		t.Fatalf("certify without entity: %d", rr.Code)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// Taking a transaction into effect asks the store to announce the transaction and each snapshot the store found stale
// (the store decides which, in the same transaction; see the store tests). The handler names the events and what they carry.
func TestEffectShareTransaction_AsksTheStoreToAnnounceTheTransactionAndItsStaleSnapshots(t *testing.T) {
	txn := &domain.ShareTransaction{TxnID: "stx-1", LegalEntityID: "le-1", TxnType: domain.ShareTxnIssue, EffectiveDate: "2026-03-01", Status: domain.ShareTxnEffective}
	fs := &fakeShares{txn: txn, snaps: []domain.OwnershipSnapshot{
		{SnapshotID: "ows-stale", LegalEntityID: "le-1", AsOf: "2026-06-30", Drift: []string{"ORD: 350 issued when certified, 400 now"}},
	}}
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	r := chi.NewRouter()
	RegisterShareRegisterRoutes(r, NewShareRegister(base, fs))
	if w := do(r, "POST", "/v1/share-transactions/stx-1/effect", nil); w.Code != http.StatusOK {
		t.Fatalf("effect: %d %s", w.Code, w.Body)
	}
	if len(fs.drafts) != 2 {
		t.Fatalf("want the transaction event and one invalidation, got %+v", fs.drafts)
	}
	if fs.drafts[0].EventType != "shares.issued" || fs.drafts[0].AggregateID != "stx-1" || fs.drafts[0].LegalEntityID != "le-1" {
		t.Fatalf("transaction event: %+v", fs.drafts[0])
	}
	inv := fs.drafts[1]
	p, _ := inv.Payload.(map[string]interface{})
	if inv.EventType != "ownership_snapshot.invalidated" || inv.AggregateID != "ows-stale" || p["caused_by_txn_id"] != "stx-1" {
		t.Fatalf("invalidation event: %+v", inv)
	}
}
