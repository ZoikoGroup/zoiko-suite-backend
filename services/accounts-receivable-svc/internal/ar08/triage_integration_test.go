//go:build integration

package ar08

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/accounts-receivable-svc/internal/kit"
	svcmiddleware "zoiko.io/accounts-receivable-svc/internal/middleware"
)

type fakeProfiles struct {
	mu     sync.Mutex
	active map[string]bool
	err    error
}

func (f *fakeProfiles) ActiveAt(_ context.Context, _, _, customer string, _ time.Time) (*kit.ProfileView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if !f.active[customer] {
		return nil, kit.Unprocessable(kit.CodeCustomerProfileInactive, "no active profile")
	}
	return &kit.ProfileView{}, nil
}

const (
	tTreasury = "treasury-1"
	tAR       = "ar-investigator-1"
	tAR2      = "ar-investigator-2"
	tNobody   = "nobody-1"
	tBoth     = "treasury-and-ar" // holds triage AND resolve (to prove the investigator rule, not the grant, decides)
)

type triageEnv struct {
	*inboundEnv
	h        http.Handler
	profiles *fakeProfiles
}

func newTriageEnv(t *testing.T, profiles kit.ProfileResolver) *triageEnv {
	t.Helper()
	e := &triageEnv{inboundEnv: newInboundEnv(t), profiles: &fakeProfiles{active: map[string]bool{}}}
	grants := map[string]map[string]bool{
		tTreasury: {ActionUnidentifiedTriage: true},
		tAR:       {ActionUnidentifiedInvestigate: true, ActionUnidentifiedResolve: true},
		tAR2:      {ActionUnidentifiedInvestigate: true, ActionUnidentifiedResolve: true},
		tBoth:     {ActionUnidentifiedTriage: true, ActionUnidentifiedInvestigate: true, ActionUnidentifiedResolve: true},
		tNobody:   {},
	}
	deps := testDeps(&fakeAuthz{grants: grants})
	deps.DB = kit.NewDB(pool)
	var pr kit.ProfileResolver = e.profiles
	if profiles != nil {
		pr = profiles
	}
	tr := NewTriage(deps, pr)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	tr.Register(r)
	e.h = r
	return e
}

func (e *triageEnv) openCase() (receiptID string, s settle) {
	e.t.Helper()
	s = e.newSettle("CUSTOMER_RECEIPT") // unidentified
	require.Equal(e.t, OutReceipted, e.handle(e.confirmedMsg(s)))
	id, _, _, _, _, _ := e.receipt(s.Txn)
	return id, s
}

const cmdBase = "/internal/v1/ar08/commands/"

func (e *triageEnv) post(principal, cmd string, body map[string]any) (int, map[string]any) {
	e.t.Helper()
	body["legal_entity_id"] = e.entity
	code, raw, _ := call(e.t, e.h, http.MethodPost, cmdBase+cmd, e.tenant, principal, "", body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (e *triageEnv) caseStatus(receiptID string) string {
	var s string
	require.NoError(e.t, pool.QueryRow(context.Background(), `SELECT status FROM ar08_unidentified_cash WHERE tenant_id = $1 AND receipt_id = $2`, e.tenant, receiptID).Scan(&s))
	return s
}

func (e *triageEnv) events(receiptID string) []string {
	rows, err := pool.Query(context.Background(), `SELECT kind FROM ar08_unidentified_cash_events WHERE tenant_id = $1 AND receipt_id = $2 ORDER BY seq`, e.tenant, receiptID)
	require.NoError(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		require.NoError(e.t, rows.Scan(&k))
		out = append(out, k)
	}
	return out
}

func (e *triageEnv) assignTo(receiptID, investigator string) {
	e.t.Helper()
	code, body := e.post(tTreasury, "assignUnidentifiedCash", map[string]any{"receipt_id": receiptID, "investigator": investigator})
	require.Equal(e.t, http.StatusOK, code, "%v", body)
}

func TestTriage_FullLifecycleIdentifiesTheCustomer(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, s := e.openCase()
	customer := uuid.NewString()
	e.profiles.active[customer] = true

	code, c := e.post(tTreasury, "assignUnidentifiedCash", map[string]any{"receipt_id": rid, "investigator": tAR, "note": "looks like a wholesale payer"})
	require.Equal(t, http.StatusOK, code, "%v", c)
	require.Equal(t, "INVESTIGATING", c["status"])
	require.Equal(t, tTreasury, c["triage_owner"])
	require.Equal(t, tAR, c["investigator"])

	code, _ = e.post(tAR, "recordUnidentifiedCashFinding", map[string]any{"receipt_id": rid, "note": "remittance names ACME", "evidence_id": "doc-1"})
	require.Equal(t, http.StatusOK, code)
	code, c = e.post(tTreasury, "escalateUnidentifiedCash", map[string]any{"receipt_id": rid, "reason": "aging"})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, c["escalated"])

	code, c = e.post(tAR, "resolveUnidentifiedCash", map[string]any{"receipt_id": rid, "resolution": "CUSTOMER_IDENTIFIED", "customer_party_id": customer, "reason": "matched remittance", "evidence_id": "doc-1"})
	require.Equal(t, http.StatusOK, code, "%v", c)
	require.Equal(t, "RESOLVED", c["status"])
	require.Equal(t, customer, c["resolved_customer_id"])

	_, got, _, _, _, _ := e.receipt(s.Txn)
	require.Equal(t, customer, got, "the person-identified customer is on the receipt")
	require.Equal(t, []string{"ASSIGN", "FINDING", "ESCALATE", "RESOLVE"}, e.events(rid))
	require.Zero(t, e.count(`SELECT count(*) FROM ar08_applications WHERE tenant_id = $1`), "identifying a customer applies nothing and posts nothing")
}

func TestTriage_ReferToTreasuryLeavesTheReceiptCustomerless(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, s := e.openCase()
	e.assignTo(rid, tAR)
	body := map[string]any{"receipt_id": rid, "resolution": "REFERRED_TO_TREASURY", "reason": "looks like an inter-bank transfer"}
	code, c := e.post(tAR, "resolveUnidentifiedCash", body)
	require.Equal(t, http.StatusOK, code, "%v", c)
	require.Equal(t, "REFERRED_TO_TREASURY", c["status"])
	_, got, _, _, _, _ := e.receipt(s.Txn)
	require.Empty(t, got)

	code, _ = e.post(tAR, "resolveUnidentifiedCash", body) // same decision again: not an error, no second event
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"ASSIGN", "REFER"}, e.events(rid))
	code, _ = e.post(tAR, "resolveUnidentifiedCash", map[string]any{"receipt_id": rid, "resolution": "CUSTOMER_IDENTIFIED", "customer_party_id": uuid.NewString(), "reason": "x", "evidence_id": "y"})
	require.Equal(t, http.StatusConflict, code, "a closed case is not resolved a different way")
}

func TestTriage_EveryCommandIsAuthorizedPerAction(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, _ := e.openCase()
	for cmd, body := range map[string]map[string]any{
		"assignUnidentifiedCash":        {"receipt_id": rid, "investigator": tAR},
		"escalateUnidentifiedCash":      {"receipt_id": rid, "reason": "r"},
		"recordUnidentifiedCashFinding": {"receipt_id": rid, "note": "n"},
		"resolveUnidentifiedCash":       {"receipt_id": rid, "resolution": "REFERRED_TO_TREASURY", "reason": "r"},
	} {
		code, _ := e.post(tNobody, cmd, body)
		require.Equal(t, http.StatusForbidden, code, cmd)
	}
	// Treasury cannot investigate or resolve; AR cannot triage.
	e.assignTo(rid, tAR)
	code, _ := e.post(tTreasury, "recordUnidentifiedCashFinding", map[string]any{"receipt_id": rid, "note": "n"})
	require.Equal(t, http.StatusForbidden, code)
	code, _ = e.post(tAR, "assignUnidentifiedCash", map[string]any{"receipt_id": rid, "investigator": tAR2})
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, "INVESTIGATING", e.caseStatus(rid))
	require.Equal(t, []string{"ASSIGN"}, e.events(rid), "refused commands leave no trace in the case")
}

func TestTriage_SegregationOfDuties(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, _ := e.openCase()
	code, _ := e.post(tBoth, "assignUnidentifiedCash", map[string]any{"receipt_id": rid, "investigator": tBoth})
	require.Equal(t, http.StatusForbidden, code, "Treasury cannot assign the case to itself")

	e.assignTo(rid, tAR)
	// Only the assigned investigator works the case, even with the grant.
	code, _ = e.post(tAR2, "recordUnidentifiedCashFinding", map[string]any{"receipt_id": rid, "note": "n"})
	require.Equal(t, http.StatusForbidden, code)
	code, _ = e.post(tAR2, "resolveUnidentifiedCash", map[string]any{"receipt_id": rid, "resolution": "REFERRED_TO_TREASURY", "reason": "r"})
	require.Equal(t, http.StatusForbidden, code)
	// the database backstop: a resolver can never equal the triage owner
	_, err := pool.Exec(context.Background(), `UPDATE ar08_unidentified_cash SET status = 'REFERRED_TO_TREASURY', resolution = 'REFERRED_TO_TREASURY', resolution_reason = 'r', resolved_by = triage_owner
		WHERE tenant_id = $1 AND receipt_id = $2`, e.tenant, rid)
	require.ErrorContains(t, err, "ar08_unidentified_sod")
}

func TestTriage_ACustomerIsOnlyEverSetAfterVerificationAndEvidence(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, s := e.openCase()
	e.assignTo(rid, tAR)
	unknown := uuid.NewString()
	good := map[string]any{"receipt_id": rid, "resolution": "CUSTOMER_IDENTIFIED", "customer_party_id": unknown, "reason": "r", "evidence_id": "ev"}

	code, _ := e.post(tAR, "resolveUnidentifiedCash", good)
	require.Equal(t, http.StatusUnprocessableEntity, code, "a customer with no active AR profile is refused")
	for name, mut := range map[string]map[string]any{
		"no evidence":                {"evidence_id": ""},
		"no reason":                  {"reason": ""},
		"not a uuid":                 {"customer_party_id": "ACME"},
		"no customer":                {"customer_party_id": ""},
		"bad resolution":             {"resolution": "GUESS"},
		"referral naming a customer": {"resolution": "REFERRED_TO_TREASURY"},
	} {
		b := map[string]any{}
		for k, v := range good {
			b[k] = v
		}
		for k, v := range mut {
			b[k] = v
		}
		code, _ := e.post(tAR, "resolveUnidentifiedCash", b)
		require.Equal(t, http.StatusBadRequest, code, name)
	}
	// the profile service failing is a refusal, not a pass
	e.profiles.active[unknown] = true
	e.profiles.err = context.DeadlineExceeded
	code, _ = e.post(tAR, "resolveUnidentifiedCash", good)
	require.Equal(t, http.StatusServiceUnavailable, code)
	e.profiles.err = nil

	_, got, _, _, _, _ := e.receipt(s.Txn)
	require.Empty(t, got, "no refusal changed the receipt")
	require.Equal(t, "INVESTIGATING", e.caseStatus(rid))
	require.Equal(t, []string{"ASSIGN"}, e.events(rid))

	// not configured at all: fail closed
	e2 := newTriageEnv(t, nil)
	e2.h = func() http.Handler {
		deps := testDeps(&fakeAuthz{grants: map[string]map[string]bool{tTreasury: {ActionUnidentifiedTriage: true}, tAR: {ActionUnidentifiedResolve: true}}})
		deps.DB = kit.NewDB(pool)
		r := chi.NewRouter()
		r.Use(svcmiddleware.TenantContext())
		NewTriage(deps, nil).Register(r)
		return r
	}()
	rid2, _ := e2.openCase()
	e2.assignTo(rid2, tAR)
	code, _ = e2.post(tAR, "resolveUnidentifiedCash", map[string]any{"receipt_id": rid2, "resolution": "CUSTOMER_IDENTIFIED", "customer_party_id": unknown, "reason": "r", "evidence_id": "e"})
	require.Equal(t, http.StatusServiceUnavailable, code)
}

func TestTriage_ReceiptStateGuardsResolution(t *testing.T) {
	e := newTriageEnv(t, nil)
	customer := uuid.NewString()
	e.profiles.active[customer] = true
	resolve := func(rid string) (int, map[string]any) {
		return e.post(tAR, "resolveUnidentifiedCash", map[string]any{"receipt_id": rid, "resolution": "CUSTOMER_IDENTIFIED", "customer_party_id": customer, "reason": "r", "evidence_id": "e"})
	}
	// blocked receipt (a control exception): refused
	rid, s := e.openCase()
	e.assignTo(rid, tAR)
	_, err := pool.Exec(context.Background(), `UPDATE ar08_receipts SET blocked = TRUE, control_exception = 'x' WHERE tenant_id = $1 AND bank_transaction_id = $2`, e.tenant, s.Txn)
	require.NoError(t, err)
	code, _ := resolve(rid)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Equal(t, "INVESTIGATING", e.caseStatus(rid))

	// a receipt that gained a customer some other way: not overwritten
	rid2, s2 := e.openCase()
	e.assignTo(rid2, tAR)
	_, err = pool.Exec(context.Background(), `UPDATE ar08_receipts SET customer_party_id = $3 WHERE tenant_id = $1 AND bank_transaction_id = $2`, e.tenant, s2.Txn, uuid.NewString())
	require.NoError(t, err)
	code, _ = resolve(rid2)
	require.Equal(t, http.StatusConflict, code)
	require.Equal(t, "INVESTIGATING", e.caseStatus(rid2))
}

func TestTriage_AReversedCaseCannotBeWorked(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, s := e.openCase()
	require.Equal(t, OutReversed, e.handle(e.reversedMsg(s, uuid.NewString(), "returned")))
	require.Equal(t, "REVERSED", e.caseStatus(rid))
	code, _ := e.post(tTreasury, "assignUnidentifiedCash", map[string]any{"receipt_id": rid, "investigator": tAR})
	require.Equal(t, http.StatusConflict, code)
	code, _ = e.post(tTreasury, "escalateUnidentifiedCash", map[string]any{"receipt_id": rid, "reason": "r"})
	require.Equal(t, http.StatusConflict, code)
}

func TestTriage_RetriesAndReassignment(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, _ := e.openCase()
	e.assignTo(rid, tAR)
	e.assignTo(rid, tAR) // same assignment again: no second event
	require.Equal(t, []string{"ASSIGN"}, e.events(rid))
	e.assignTo(rid, tAR2) // reassigned: a new event, the new investigator owns the case
	require.Equal(t, []string{"ASSIGN", "ASSIGN"}, e.events(rid))
	code, _ := e.post(tAR, "recordUnidentifiedCashFinding", map[string]any{"receipt_id": rid, "note": "n"})
	require.Equal(t, http.StatusForbidden, code, "the previous investigator no longer owns it")

	// escalation is once; the first reason stands
	code, c := e.post(tTreasury, "escalateUnidentifiedCash", map[string]any{"receipt_id": rid, "reason": "first"})
	require.Equal(t, http.StatusOK, code)
	code, c2 := e.post(tTreasury, "escalateUnidentifiedCash", map[string]any{"receipt_id": rid, "reason": "second"})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "first", c2["escalation_reason"])
	require.Equal(t, c["version"], c2["version"])
	require.Equal(t, []string{"ASSIGN", "ASSIGN", "ESCALATE"}, e.events(rid))
}

func TestTriage_IdempotencyKeyReplaysTheStoredAnswer(t *testing.T) {
	e := newTriageEnv(t, nil)
	rid, _ := e.openCase()
	body := map[string]any{"legal_entity_id": e.entity, "receipt_id": rid, "investigator": tAR}
	code, _, _ := call(t, e.h, http.MethodPost, cmdBase+"assignUnidentifiedCash", e.tenant, tTreasury, "key-1", body)
	require.Equal(t, http.StatusOK, code)
	code, _, hdr := call(t, e.h, http.MethodPost, cmdBase+"assignUnidentifiedCash", e.tenant, tTreasury, "key-1", body)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "true", hdr.Get("Idempotent-Replay"))
	require.Equal(t, []string{"ASSIGN"}, e.events(rid))
}

func TestTriage_EntityAndTenantScope(t *testing.T) {
	e := newTriageEnv(t, nil)
	other := newTriageEnv(t, nil)
	rid, _ := e.openCase()
	// another legal entity's command reads the case as absent
	code, _, _ := call(t, e.h, http.MethodPost, cmdBase+"assignUnidentifiedCash", e.tenant, tTreasury, "",
		map[string]any{"legal_entity_id": uuid.NewString(), "receipt_id": rid, "investigator": tAR})
	require.Equal(t, http.StatusNotFound, code)
	// another tenant cannot touch or list it
	code, _, _ = call(t, e.h, http.MethodPost, cmdBase+"assignUnidentifiedCash", other.tenant, tTreasury, "",
		map[string]any{"legal_entity_id": e.entity, "receipt_id": rid, "investigator": tAR})
	require.Equal(t, http.StatusNotFound, code)
	_, raw, _ := call(t, e.h, http.MethodGet, "/internal/v1/ar08/getUnidentifiedCash", other.tenant, tTreasury, "", nil)
	var out struct{ Cases []map[string]any }
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Empty(t, out.Cases)
	require.Equal(t, "OPEN", e.caseStatus(rid))
}

func TestTriage_QueryShowsAgingOwnerAndEscalation(t *testing.T) {
	e := newTriageEnv(t, nil)
	old, _ := e.openCase()
	fresh, _ := e.openCase()
	_, err := pool.Exec(context.Background(), `UPDATE ar08_unidentified_cash SET opened_at = $3 WHERE tenant_id = $1 AND receipt_id = $2`, e.tenant, old, testNow.AddDate(0, 0, -10))
	require.NoError(t, err)
	e.assignTo(old, tAR)
	code, _ := e.post(tTreasury, "escalateUnidentifiedCash", map[string]any{"receipt_id": old, "reason": "aging"})
	require.Equal(t, http.StatusOK, code)

	list := func(q string) []map[string]any {
		_, raw, _ := call(t, e.h, http.MethodGet, "/internal/v1/ar08/getUnidentifiedCash"+q, e.tenant, tTreasury, "", nil)
		var out struct {
			Cases []map[string]any `json:"cases"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		return out.Cases
	}
	all := list("")
	require.Len(t, all, 2)
	require.Equal(t, old, all[0]["receipt_id"], "oldest first")
	require.EqualValues(t, 10, all[0]["age_days"])
	require.EqualValues(t, 0, all[1]["age_days"])
	require.Equal(t, fresh, all[1]["receipt_id"])
	esc := list("?escalated=true")
	require.Len(t, esc, 1)
	require.Equal(t, old, esc[0]["receipt_id"])
	require.Empty(t, list("?status=RESOLVED"))
}
