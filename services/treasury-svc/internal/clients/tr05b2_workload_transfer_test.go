package clients_test

// Tracker TR-05b2 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B50): a settled cross-entity transfer's journal
// and intercompany pair go as treasury's own workload, over real mutual TLS to stand-ins of the workload ports (the
// TR-05d4c rig), under the same per-tenant switch as a return's correction.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/domain"
)

var tr05b2Period = domain.PostingPeriod{Key: "FY27-P09", Date: "2026-12-18", State: "OPEN", PostingAllowed: true}

func tr05b2Lineage() *domain.PostingLineage {
	return &domain.PostingLineage{
		Authorizations: []domain.LineageAuthorization{{Role: "MAKER", PrincipalID: "maker-1"}, {Role: "EXECUTOR", PrincipalID: "executor-1"}},
		Evidence:       []domain.LineageEvidence{{Kind: "PAYMENT_ATTEMPT", Ref: "att-1"}, {Kind: "DEBIT_LEG", Ref: "stmt-line-9"}},
	}
}

const tr05b2Transfer = "6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f"

// The requests treasury's workload sends for the transfer below (keys sorted, as re-encoded by the stand-in).
const (
	tr05b2LedgerRequest = `{"correlation_id":"corr-t","description":"Treasury transfer 6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f","document_date":"2026-12-18","fiscal_period":"FY27-P09","legal_entity_id":"ent-a","lineage":{"authorizations":[{"principal_id":"maker-1","role":"MAKER"},{"principal_id":"executor-1","role":"EXECUTOR"}],"evidence":[{"kind":"PAYMENT_ATTEMPT","ref":"att-1"},{"kind":"DEBIT_LEG","ref":"stmt-line-9"}]},"lines":[{"credit_amount":250.5,"mapping_key":"TREASURY_TRANSFER_SOURCE"},{"debit_amount":250.5,"mapping_key":"TREASURY_TRANSFER_TARGET"}],"posting_date":"2026-12-18","source_event_id":"6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f","transaction_currency":"USD"}`
	tr05b2PairRequest   = `{"amount":250.5,"currency_code":"USD","source_journal_id":"j-corr","source_legal_entity_id":"ent-a","target_legal_entity_id":"ent-b"}`
)

// settle makes the transfer's three calls for tenant, as the person ops-1: look up the journal, post it, pair it.
func (rg *wlRig) settle(tenant string, lineage *domain.PostingLineage) map[string]error {
	ctx := context.Background()
	errs := map[string]error{}
	_, _, errs["find"] = rg.tc.FindTreasuryTransferJournal(ctx, tenant, "ops-1", "corr-t", tr05b2Transfer)
	_, errs["post"] = rg.tc.PostTreasuryTransferJournal(ctx, tenant, "ops-1", "corr-t", "ent-a", tr05b2Period, tr05b2Transfer, "250.50", "USD", lineage)
	_, errs["pair"] = rg.tc.PairTreasuryTransferIntercompany(ctx, tenant, "ops-1", "corr-t", "ent-a", "ent-b", "j-corr", "250.50", "USD")
	return errs
}

func noErrors(t *testing.T, errs map[string]error) {
	t.Helper()
	for call, err := range errs {
		if err != nil {
			t.Fatalf("%s: %v", call, err)
		}
	}
}

func TestTR05b2_TreasuryPostsAndPairsTheTransferAsItsOwnWorkload(t *testing.T) {
	rg := newWLRig(t)
	noErrors(t, rg.settle("t1", tr05b2Lineage()))
	if rg.tc.TransferPostingIdentity("t1") != domain.CorrectionIdentityWorkload {
		t.Fatal("identity")
	}
	if len(rg.plain)+len(rg.plainIC) != 0 {
		t.Fatalf("forwarded calls %+v %+v", rg.plain, rg.plainIC)
	}
	paths := []string{}
	for _, q := range append(append([]wlRequest{}, rg.gl...), rg.ic...) {
		paths = append(paths, q.method+" "+q.path)
		if q.principal != "" || q.tenant != "t1" || q.correlation != "corr-t" || !strings.HasPrefix(q.auth, "Bearer t1|") {
			t.Fatalf("request %+v", q)
		}
	}
	if got := strings.Join(paths, ","); got != "GET /v1/postings/by-source,POST /v1/postings/events,POST /v1/intercompany/entries" {
		t.Fatalf("paths %s", got)
	}
	// The journal is the transfer's own, under its id, with the lineage as given; nobody is named as accountable.
	post := rg.gl[1].body
	if post["source_event_id"] != tr05b2Transfer || post["legal_entity_id"] != "ent-a" || post["correction"] != nil ||
		post["accountable_actor_id"] != nil || post["override_soft_close"] != nil {
		t.Fatalf("post body %+v", post)
	}
	// The exact requests, pinned: general-ledger-svc's and intercompany-accounting-svc's own tests replay these bytes
	// (TestTR05b2_TreasurysOwnRequest...), so the two sides cannot drift apart unnoticed.
	if got, _ := json.Marshal(post); string(got) != tr05b2LedgerRequest {
		t.Fatalf("general-ledger-svc request\n got %s\nwant %s", got, tr05b2LedgerRequest)
	}
	if got, _ := json.Marshal(rg.ic[0].body); string(got) != tr05b2PairRequest {
		t.Fatalf("intercompany-accounting-svc request\n got %s\nwant %s", got, tr05b2PairRequest)
	}
	if pair := rg.ic[0].body; pair["source_journal_id"] != "j-corr" || pair["source_legal_entity_id"] != "ent-a" ||
		pair["target_legal_entity_id"] != "ent-b" || pair["lineage"] != nil {
		t.Fatalf("pair body %+v", pair)
	}
	if rg.tokens != 2 {
		t.Fatalf("%d envelopes", rg.tokens)
	}
	// A return's correction in the same tenant reuses the same envelopes: one switch, one identity.
	if err := rg.correct("t1"); err != nil || rg.tokens != 2 {
		t.Fatalf("correction after the transfer: %v, %d envelopes", err, rg.tokens)
	}
}

func TestTR05b2_AListedTenantStillForwardsTheTransferAsBefore(t *testing.T) {
	rg := newWLRig(t, "t-legacy")
	noErrors(t, rg.settle("t-legacy", tr05b2Lineage()))
	if rg.tc.TransferPostingIdentity("t-legacy") != domain.CorrectionIdentityForwarded {
		t.Fatal("identity")
	}
	if len(rg.gl)+len(rg.ic) != 0 || rg.tokens != 0 || len(rg.plain) != 2 || len(rg.plainIC) != 1 {
		t.Fatalf("workload %d/%d, envelopes %d, plain %d/%d", len(rg.gl), len(rg.ic), rg.tokens, len(rg.plain), len(rg.plainIC))
	}
	for _, q := range append(append([]wlRequest{}, rg.plain...), rg.plainIC...) {
		// The interim request, unchanged: the person's principal, no envelope, and no lineage (general-ledger-svc
		// refuses lineage from a person).
		if q.principal != "ops-1" || q.auth != "" || q.tenant != "t-legacy" || (q.body != nil && q.body["lineage"] != nil) {
			t.Fatalf("forwarded %+v", q)
		}
	}
	// A forwarded posting needs no lineage.
	rg = newWLRig(t, "t-legacy")
	if _, err := rg.tc.PostTreasuryTransferJournal(context.Background(), "t-legacy", "ops-1", "c", "ent-a", tr05b2Period, tr05b2Transfer, "1", "USD", nil); err != nil {
		t.Fatalf("forwarded without lineage: %v", err)
	}
}

func TestTR05b2_WithoutAnEnvelopeNothingIsSentAndNothingForwarded(t *testing.T) {
	for name, c := range map[string]struct {
		tenant string
		setup  func(*wlRig)
		want   error
	}{
		"tenant not enrolled":          {"t-new", nil, domain.ErrWorkloadIdentityRefused},
		"enrolment unreadable":         {"down", nil, domain.ErrWorkloadIdentityUnavailable},
		"identity-context unreachable": {"t1", func(rg *wlRig) { rg.idSrv.Close() }, domain.ErrWorkloadIdentityUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			rg := newWLRig(t)
			if c.setup != nil {
				c.setup(rg)
			}
			for call, err := range rg.settle(c.tenant, tr05b2Lineage()) {
				if !errors.Is(err, c.want) {
					t.Errorf("%s: %v, want %v", call, err, c.want)
				}
				if errors.Is(err, domain.ErrTransferLedgerRefused) || errors.Is(err, domain.ErrGLServiceUnavailable) ||
					errors.Is(err, domain.ErrTransferIntercompanyRefused) || errors.Is(err, domain.ErrIntercompanyServiceUnavailable) {
					t.Errorf("%s: an identity failure reported as the receiving service's: %v", call, err)
				}
			}
			if len(rg.gl)+len(rg.ic)+len(rg.plain)+len(rg.plainIC) != 0 {
				t.Fatalf("sent: workload %d/%d, forwarded %d/%d", len(rg.gl), len(rg.ic), len(rg.plain), len(rg.plainIC))
			}
		})
	}
}

// The workload never posts a transfer's journal without its lineage, and asks nobody for an envelope to try.
func TestTR05b2_TheWorkloadPostsNothingWithoutLineage(t *testing.T) {
	rg := newWLRig(t)
	_, err := rg.tc.PostTreasuryTransferJournal(context.Background(), "t1", "ops-1", "c", "ent-a", tr05b2Period, tr05b2Transfer, "1", "USD", nil)
	if !errors.Is(err, domain.ErrTransferLineageInvalid) || len(rg.gl)+len(rg.plain) != 0 || rg.tokens != 0 {
		t.Fatalf("%v; sent %d/%d, envelopes %d", err, len(rg.gl), len(rg.plain), rg.tokens)
	}
}

// general-ledger-svc's answers on its workload port: a refusal is definitive and names its code; a period refusal is
// still the period's; an outage, a timeout or a rate limit is an outage.
func TestTR05b2_LedgerAnswersToTheWorkload(t *testing.T) {
	for _, c := range []struct {
		status    int
		code      string
		post, get error
	}{
		{403, "workload_scope", domain.ErrTransferLedgerRefused, domain.ErrTransferLedgerRefused},
		{403, "forbidden", domain.ErrTransferLedgerRefused, domain.ErrTransferLedgerRefused},
		{400, "invalid_lineage", domain.ErrTransferLedgerRefused, domain.ErrTransferLedgerRefused},
		{409, "source_event_conflict", domain.ErrTransferLedgerRefused, domain.ErrTransferLedgerRefused},
		{401, "invalid_dpop_proof", domain.ErrTransferLedgerRefused, domain.ErrTransferLedgerRefused},
		{412, "period_locked", domain.ErrAccountingPeriodNotOpen, domain.ErrTransferLedgerRefused},
		{503, "store_unavailable", domain.ErrGLServiceUnavailable, domain.ErrGLServiceUnavailable},
		{408, "timeout", domain.ErrGLServiceUnavailable, domain.ErrGLServiceUnavailable},
		{429, "rate_limited", domain.ErrGLServiceUnavailable, domain.ErrGLServiceUnavailable},
	} {
		t.Run(c.code, func(t *testing.T) {
			rg := newWLRig(t)
			rg.glAnswer = func(wlRequest) (int, string) { return c.status, `{"error":"` + c.code + `","message":"m"}` }
			_, err := rg.tc.PostTreasuryTransferJournal(context.Background(), "t1", "ops-1", "c", "ent-a", tr05b2Period, tr05b2Transfer, "1", "USD", tr05b2Lineage())
			if !errors.Is(err, c.post) {
				t.Fatalf("post: %v, want %v", err, c.post)
			}
			if errors.Is(c.post, domain.ErrTransferLedgerRefused) && !strings.Contains(err.Error(), c.code) {
				t.Fatalf("the refusal should name general-ledger-svc's code: %v", err)
			}
			if _, _, err := rg.tc.FindTreasuryTransferJournal(context.Background(), "t1", "ops-1", "c", tr05b2Transfer); !errors.Is(err, c.get) {
				t.Fatalf("find: %v, want %v", err, c.get)
			}
			if len(rg.plain) != 0 {
				t.Fatal("a refusal was forwarded")
			}
		})
	}
	// Nothing under the transfer's id yet.
	rg := newWLRig(t)
	rg.glAnswer = func(wlRequest) (int, string) { return 404, `{"error":"posting_execution_not_found"}` }
	if j, found, err := rg.tc.FindTreasuryTransferJournal(context.Background(), "t1", "ops-1", "c", tr05b2Transfer); err != nil || found || j != "" {
		t.Fatalf("none: %q %v %v", j, found, err)
	}
}

func TestTR05b2_IntercompanyAnswersToTheWorkload(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{403, `{"error":"workload_scope"}`, domain.ErrTransferIntercompanyRefused},
		{409, `{"error":"source_journal_conflict"}`, domain.ErrTransferIntercompanyRefused},
		{503, `{"error":"gl_query_failed"}`, domain.ErrIntercompanyServiceUnavailable},
		{201, `{}`, domain.ErrIntercompanyServiceUnavailable},
	} {
		t.Run(c.body, func(t *testing.T) {
			rg := newWLRig(t)
			rg.icAnswer = func(wlRequest) (int, string) { return c.status, c.body }
			_, err := rg.tc.PairTreasuryTransferIntercompany(context.Background(), "t1", "ops-1", "c", "ent-a", "ent-b", "j-1", "1", "USD")
			if !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
	// An earlier pair of the same journal is the answer.
	rg := newWLRig(t)
	rg.icAnswer = func(wlRequest) (int, string) { return 200, `{"intercompany_entry_id":"ic-earlier"}` }
	if id, err := rg.tc.PairTreasuryTransferIntercompany(context.Background(), "t1", "ops-1", "c", "ent-a", "ent-b", "j-1", "1", "USD"); err != nil || id != "ic-earlier" {
		t.Fatalf("replay: %q %v", id, err)
	}
	_ = clients.AudienceIntercompany
}
