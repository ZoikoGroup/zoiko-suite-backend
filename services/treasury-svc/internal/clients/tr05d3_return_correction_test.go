package clients_test

// Tracker TR-05d3: the requests that correct a verified return, and how each answer is classified. A definitive
// refusal is told apart from an outage, and general-ledger-svc's period and mapping refusals from its other ones.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

type tr05d3Call struct {
	method, path, tenant, principal, correlation string
	body                                         map[string]any
}

// tr05d3Server answers every request with status and body, recording what it was asked.
func tr05d3Server(t *testing.T, status int, body string) (*httptest.Server, *[]tr05d3Call) {
	t.Helper()
	var calls []tr05d3Call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := tr05d3Call{method: r.Method, path: r.URL.Path, tenant: r.Header.Get("X-Tenant-Id"), principal: r.Header.Get("X-Principal-Id"),
			correlation: r.Header.Get("X-Correlation-ID")}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			d := json.NewDecoder(strings.NewReader(string(b)))
			d.UseNumber()
			if err := d.Decode(&c.body); err != nil {
				t.Errorf("body: %v", err)
			}
		}
		calls = append(calls, c)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestTR05d3_TheOriginalJournalIsReadWithItsLines(t *testing.T) {
	srv, calls := tr05d3Server(t, http.StatusOK, `{"journal_id":"j-1","tenant_id":"t1","legal_entity_id":"ent-a","status":"FINALIZED",
		"currency_code":"USD","posting_date":"2026-12-18","lines":[
		{"journal_line_id":"l-1","account_code":"1100","debit_amount":1000.0000,"credit_amount":0},
		{"journal_line_id":"l-2","account_code":"1000","debit_amount":"0","credit_amount":"1000.25"}]}`)
	j, err := tr16bClient(srv.URL).GetLedgerJournal(context.Background(), "t1", "ops-1", "corr-1", "j-1")
	if err != nil {
		t.Fatal(err)
	}
	if j.JournalID != "j-1" || j.TenantID != "t1" || j.LegalEntityID != "ent-a" || j.Status != "FINALIZED" || j.CurrencyCode != "USD" ||
		len(j.Lines) != 2 || j.Lines[0].JournalLineID != "l-1" || j.Lines[0].DebitAmount != "1000" || j.Lines[1].CreditAmount != "1000.25" {
		t.Fatalf("journal %+v", j)
	}
	c := (*calls)[0]
	if c.method != http.MethodGet || c.path != "/v1/journals/j-1" || c.tenant != "t1" || c.principal != "ops-1" || c.correlation != "corr-1" {
		t.Fatalf("request %+v", c)
	}
	for status, want := range map[int]error{
		http.StatusNotFound:            domain.ErrLedgerJournalNotFound,
		http.StatusForbidden:           domain.ErrLedgerRefused,
		http.StatusInternalServerError: domain.ErrGLServiceUnavailable,
		http.StatusTooManyRequests:     domain.ErrGLServiceUnavailable,
	} {
		srv, _ := tr05d3Server(t, status, `{"error":"x"}`)
		if _, err := tr16bClient(srv.URL).GetLedgerJournal(context.Background(), "t1", "ops-1", "c", "j-1"); !errors.Is(err, want) {
			t.Errorf("%d: %v, want %v", status, err, want)
		}
	}
	if _, err := tr16bClient("http://127.0.0.1:1").GetLedgerJournal(context.Background(), "t1", "ops-1", "c", "j-1"); !errors.Is(err, domain.ErrGLServiceUnavailable) {
		t.Errorf("unreachable: %v", err)
	}
}

func tr05d3Posting() *domain.ReturnCorrectionPosting {
	return &domain.ReturnCorrectionPosting{SourceEventID: "treasury-return:ret-1", LegalEntityID: "ent-a",
		Period: domain.PostingPeriod{Key: "2026-12", Date: "2026-12-20", PostingAllowed: true}, CurrencyCode: "USD",
		CorrectsJournalID: "j-orig", CorrectionType: domain.CorrectionTypeAdjustment, Reason: "returned", EvidenceRef: "stmt-7",
		Lines: []domain.ReturnCorrectionLine{
			{CorrectsLineID: "l-cash", DebitAmount: "390"},
			{CorrectsLineID: "l-cash", MappingKey: domain.ReturnFeeMappingKey, DebitAmount: "10"},
			{CorrectsLineID: "l-recv", CreditAmount: "400"},
		}}
}

func TestTR05d3_TheCorrectionIsPostedAsALinkedCorrection(t *testing.T) {
	srv, calls := tr05d3Server(t, http.StatusCreated, `{"journal_id":"j-corr","status":"COMMITTED"}`)
	id, err := tr16bClient(srv.URL).PostReturnCorrection(context.Background(), "t1", "ops-1", "corr-1", tr05d3Posting())
	if err != nil || id != "j-corr" {
		t.Fatalf("%q %v", id, err)
	}
	c := (*calls)[0]
	b := c.body
	if c.method != http.MethodPost || c.path != "/v1/postings/events" || c.principal != "ops-1" || c.correlation != "corr-1" ||
		b["legal_entity_id"] != "ent-a" || b["fiscal_period"] != "2026-12" || b["source_event_id"] != "treasury-return:ret-1" ||
		b["transaction_currency"] != "USD" || b["document_date"] != "2026-12-20" || b["posting_date"] != "2026-12-20" {
		t.Fatalf("request %+v", c)
	}
	// The body's correlation id is the return's identity, so a retry sends the same request (general-ledger-svc
	// compares a repeated correction in full).
	if b["correlation_id"] != "treasury-return:ret-1" {
		t.Fatalf("correlation_id %v", b["correlation_id"])
	}
	corr := b["correction"].(map[string]any)
	if corr["corrects_journal_id"] != "j-orig" || corr["correction_type"] != "ADJUSTMENT" || corr["correction_reason"] != "returned" ||
		corr["evidence_ref"] != "stmt-7" {
		t.Fatalf("correction %+v", corr)
	}
	lines := b["lines"].([]any)
	l0, l1, l2 := lines[0].(map[string]any), lines[1].(map[string]any), lines[2].(map[string]any)
	if len(lines) != 3 || l0["corrects_line_id"] != "l-cash" || l0["debit_amount"] != json.Number("390") || l0["mapping_key"] != nil ||
		l0["credit_amount"] != nil || l1["mapping_key"] != "TREASURY_TRANSFER_RETURN_FEE" || l1["debit_amount"] != json.Number("10") ||
		l2["corrects_line_id"] != "l-recv" || l2["credit_amount"] != json.Number("400") || l2["debit_amount"] != nil {
		t.Fatalf("lines %+v", lines)
	}

	for name, tc := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"period locked":            {http.StatusPreconditionFailed, `{"error":"period_locked"}`, domain.ErrAccountingPeriodNotOpen},
		"soft close":               {http.StatusPreconditionFailed, `{"error":"soft_close_override_required"}`, domain.ErrAccountingPeriodNotOpen},
		"mapping missing":          {http.StatusUnprocessableEntity, `{"error":"posting_rule_ambiguous"}`, domain.ErrLedgerMappingMissing},
		"not exact":                {http.StatusUnprocessableEntity, `{"error":"correction_not_exact_reversal"}`, domain.ErrLedgerRefused},
		"source conflict":          {http.StatusConflict, `{"error":"source_event_conflict"}`, domain.ErrLedgerRefused},
		"forbidden":                {http.StatusForbidden, `{"error":"forbidden"}`, domain.ErrLedgerRefused},
		"unavailable":              {http.StatusServiceUnavailable, `{"error":"store_unavailable"}`, domain.ErrGLServiceUnavailable},
		"timeout":                  {http.StatusRequestTimeout, `{}`, domain.ErrGLServiceUnavailable},
		"a failed prior execution": {http.StatusOK, `{"status":"FAILED","journal_id":null}`, domain.ErrLedgerRefused},
		"an unreadable answer":     {http.StatusCreated, `not json`, domain.ErrGLServiceUnavailable},
	} {
		srv, _ := tr05d3Server(t, tc.status, tc.body)
		if _, err := tr16bClient(srv.URL).PostReturnCorrection(context.Background(), "t1", "ops-1", "c", tr05d3Posting()); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func TestTR05d3_TheIntercompanyCorrectionAndItsSourceLeg(t *testing.T) {
	srv, calls := tr05d3Server(t, http.StatusCreated, `{"correction_id":"ic-corr-1","status":"INCOMPLETE"}`)
	c := tr16bClient(srv.URL)
	id, err := c.OpenIntercompanyCorrection(context.Background(), "t1", "ops-1", "corr-1", "ic/entry 1", "treasury-return:ret-1", "400", "returned", "stmt-7")
	if err != nil || id != "ic-corr-1" {
		t.Fatalf("%q %v", id, err)
	}
	open := (*calls)[0]
	if open.method != http.MethodPost || open.path != "/v1/intercompany/entries/ic/entry 1/corrections" || open.principal != "ops-1" ||
		open.body["correction_ref"] != "treasury-return:ret-1" || open.body["principal"] != json.Number("400") ||
		open.body["reason"] != "returned" || open.body["evidence_ref"] != "stmt-7" || open.body["counterparty_principal"] != nil {
		t.Fatalf("open %+v", open)
	}
	if err := c.RecordIntercompanySourceLeg(context.Background(), "t1", "ops-1", "corr-1", "ic-corr-1", "j-corr", "stmt-7"); err != nil {
		t.Fatal(err)
	}
	leg := (*calls)[1]
	if leg.path != "/v1/intercompany/corrections/ic-corr-1/legs" || leg.body["leg"] != "source" || leg.body["correction_journal_id"] != "j-corr" ||
		leg.body["evidence_ref"] != "stmt-7" {
		t.Fatalf("leg %+v", leg)
	}
	for status, want := range map[int]error{
		http.StatusConflict:            domain.ErrIntercompanyRefused,
		http.StatusUnprocessableEntity: domain.ErrIntercompanyRefused,
		http.StatusNotFound:            domain.ErrIntercompanyRefused,
		http.StatusServiceUnavailable:  domain.ErrIntercompanyServiceUnavailable,
		http.StatusTooManyRequests:     domain.ErrIntercompanyServiceUnavailable,
	} {
		srv, _ := tr05d3Server(t, status, `{"error":"x"}`)
		c := tr16bClient(srv.URL)
		if _, err := c.OpenIntercompanyCorrection(context.Background(), "t1", "p", "c", "e", "r", "1", "x", "y"); !errors.Is(err, want) {
			t.Errorf("open %d: %v, want %v", status, err, want)
		}
		if err := c.RecordIntercompanySourceLeg(context.Background(), "t1", "p", "c", "ic", "j", "y"); !errors.Is(err, want) {
			t.Errorf("leg %d: %v, want %v", status, err, want)
		}
	}
	// An answer with no correction id is not taken as success.
	srv, _ = tr05d3Server(t, http.StatusCreated, `{}`)
	if _, err := tr16bClient(srv.URL).OpenIntercompanyCorrection(context.Background(), "t1", "p", "c", "e", "r", "1", "x", "y"); !errors.Is(err, domain.ErrIntercompanyServiceUnavailable) {
		t.Errorf("no id: %v", err)
	}
}
