package statementevidence_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/statementevidence"
)

const (
	tenant = "11111111-1111-1111-1111-111111111111"
	entity = "22222222-2222-2222-2222-222222222222"
)

type fakeStore struct {
	mu      sync.Mutex
	seen    []domain.StatementTransaction
	corr    []string
	outcome string
	errs    []error // returned in order, then nil
}

func (f *fakeStore) ApplyStatementTransaction(_ context.Context, t domain.StatementTransaction, correlationID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, t)
	f.corr = append(f.corr, correlationID)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return "", "", err
		}
	}
	return f.outcome, "pay-1", nil
}

func data() map[string]any {
	return map[string]any{
		"transaction_id": "txn-1", "tenant_id": tenant, "legal_entity_id": entity, "statement_id": "st-1",
		"statement_line_id": "line-1", "connection_id": "conn-1", "bank_account_id": "acct-1",
		"transaction_date": "2026-12-10T00:00:00Z", "amount": "-1250.4", "currency": "GBP",
		"raw_reference": " e2e-1 ", "mapping_version": "v1",
	}
}

func canonical(t *testing.T, d map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"id": "ev-1", "type": "com.zoikosuite.banking.canonical-transaction.confirmed", "tenantid": tenant,
		"legalentityid": entity, "correlationid": "corr-1", "data": d,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func legacy(t *testing.T, d map[string]any) []byte {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"event_id": "ev-2", "event_type": "banking.transaction.confirmed", "tenant_id": tenant, "legal_entity_id": entity, "payload": d,
	})
	return b
}

func TestHandle_CanonicalEnvelope(t *testing.T) {
	s := &fakeStore{outcome: domain.MatchSettled}
	out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), canonical(t, data()))
	if err != nil || out != "settled" {
		t.Fatalf("outcome = %s %v", out, err)
	}
	got := s.seen[0]
	want := domain.StatementTransaction{
		TenantID: tenant, LegalEntityID: entity, TransactionID: "txn-1", StatementID: "st-1", StatementLineID: "line-1",
		BankAccountID: "acct-1", TransactionDate: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), Amount: "-1250.4",
		Currency: "GBP", RawReference: "e2e-1",
	}
	if got != want {
		t.Fatalf("transaction = %+v\nwant          %+v", got, want)
	}
	if s.corr[0] != "corr-1" {
		t.Fatalf("correlation = %s", s.corr[0])
	}
}

func TestHandle_LegacyEnvelopeAndNumberAmount(t *testing.T) {
	s := &fakeStore{outcome: domain.MatchConfirmed}
	d := data()
	d["amount"] = json.RawMessage(`-1250.40`) // a JSON number: kept as its exact digits, never a float
	out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), legacy(t, d))
	if err != nil || out != "confirmed" {
		t.Fatalf("outcome = %s %v", out, err)
	}
	if s.seen[0].Amount != "-1250.40" || s.corr[0] != "bank-transaction-event-ev-2" {
		t.Fatalf("amount = %s, correlation = %s", s.seen[0].Amount, s.corr[0])
	}
}

func TestHandle_OutcomeLabels(t *testing.T) {
	for store, want := range map[string]string{
		"NO_MATCH": statementevidence.OutcomeNoMatch, "DUPLICATE": statementevidence.OutcomeDuplicate,
		domain.MatchConflict: "conflict", domain.MatchHeld: "held", domain.MatchAmbiguous: "ambiguous", domain.MatchUnlinked: "unlinked",
	} {
		s := &fakeStore{outcome: store}
		if out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), canonical(t, data())); err != nil || out != want {
			t.Errorf("%s: outcome = %s %v, want %s", store, out, err, want)
		}
	}
}

func TestHandle_MalformedAndIgnored(t *testing.T) {
	type tc struct {
		name   string
		mutate func(map[string]any)
		want   string
	}
	cases := []tc{
		{"payload names another tenant", func(d map[string]any) { d["tenant_id"] = "33333333-3333-3333-3333-333333333333" }, statementevidence.OutcomeMalformed},
		{"legal entity not a uuid", func(d map[string]any) { d["legal_entity_id"] = "le-1" }, statementevidence.OutcomeMalformed},
		{"no legal entity", func(d map[string]any) { delete(d, "legal_entity_id") }, statementevidence.OutcomeMalformed},
		{"no statement line", func(d map[string]any) { d["statement_line_id"] = "" }, statementevidence.OutcomeMalformed},
		{"no currency", func(d map[string]any) { d["currency"] = " " }, statementevidence.OutcomeMalformed},
		{"no date", func(d map[string]any) { delete(d, "transaction_date") }, statementevidence.OutcomeMalformed},
		{"amount missing", func(d map[string]any) { delete(d, "amount") }, statementevidence.OutcomeMalformed},
		{"amount null", func(d map[string]any) { d["amount"] = nil }, statementevidence.OutcomeMalformed},
		{"amount not a number", func(d map[string]any) { d["amount"] = "-12,50" }, statementevidence.OutcomeMalformed},
		{"no reference", func(d map[string]any) { d["raw_reference"] = "  " }, statementevidence.OutcomeIgnored},
		{"money in", func(d map[string]any) { d["amount"] = "1250.4" }, statementevidence.OutcomeIgnored},
		{"negative zero", func(d map[string]any) { d["amount"] = "-0.00" }, statementevidence.OutcomeIgnored},
		{"zero", func(d map[string]any) { d["amount"] = "0" }, statementevidence.OutcomeIgnored},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &fakeStore{outcome: domain.MatchSettled}
			d := data()
			c.mutate(d)
			out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), canonical(t, d))
			if err != nil || out != c.want {
				t.Fatalf("outcome = %s %v, want %s", out, err, c.want)
			}
			if len(s.seen) != 0 {
				t.Fatalf("the store must not be called")
			}
		})
	}
	h := statementevidence.NewHandler(&fakeStore{}, zap.NewNop())
	if out, _ := h.Handle(context.Background(), []byte("{")); out != statementevidence.OutcomeMalformed {
		t.Errorf("garbage = %s", out)
	}
	other, _ := json.Marshal(map[string]any{"id": "x", "type": "com.zoikosuite.banking.statement.accepted", "tenantid": tenant, "data": map[string]any{}})
	if out, _ := h.Handle(context.Background(), other); out != statementevidence.OutcomeIgnored {
		t.Errorf("other event type = %s", out)
	}
	noTenant, _ := json.Marshal(map[string]any{"id": "x", "type": "com.zoikosuite.banking.canonical-transaction.confirmed", "data": data()})
	if out, _ := h.Handle(context.Background(), noTenant); out != statementevidence.OutcomeMalformed {
		t.Errorf("no envelope tenant = %s", out)
	}
}

func TestHandle_StoreErrors(t *testing.T) {
	s := &fakeStore{errs: []error{domain.ErrStoreUnavailable}}
	h := statementevidence.NewHandler(s, zap.NewNop())
	if _, err := h.Handle(context.Background(), canonical(t, data())); err == nil || !statementevidence.IsTransient(err) {
		t.Fatalf("outage: expected a transient error, got %v", err)
	}
	s = &fakeStore{errs: []error{domain.ErrInvalidSubject}}
	if out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), canonical(t, data())); err != nil || out != statementevidence.OutcomeMalformed {
		t.Fatalf("invalid data: outcome = %s %v", out, err)
	}
	if statementevidence.IsTransient(errors.New("boom")) {
		t.Fatal("an unclassified error must not be retried forever")
	}
}

type fakeReader struct {
	mu        sync.Mutex
	msgs      []kafka.Message
	next      int
	committed []kafka.Message
}

func (f *fakeReader) FetchMessage(ctx context.Context) (kafka.Message, error) {
	f.mu.Lock()
	if f.next < len(f.msgs) {
		m := f.msgs[f.next]
		f.next++
		f.mu.Unlock()
		return m, nil
	}
	f.mu.Unlock()
	<-ctx.Done()
	return kafka.Message{}, ctx.Err()
}

func (f *fakeReader) CommitMessages(_ context.Context, msgs ...kafka.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.committed = append(f.committed, msgs...)
	return nil
}

func (f *fakeReader) Close() error { return nil }

// Statement evidence is never dropped: an outage is retried until the store answers, and only then
// is the message committed.
func TestRun_RetriesOutageThenCommits(t *testing.T) {
	s := &fakeStore{outcome: domain.MatchSettled, errs: []error{domain.ErrStoreUnavailable, domain.ErrStoreUnavailable}}
	r := &fakeReader{msgs: []kafka.Message{{Value: canonical(t, data()), Offset: 7}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	outcomes := make(chan string, 1)
	go statementevidence.Run(ctx, r, statementevidence.NewHandler(s, zap.NewNop()), zap.NewNop(), func(o string) { outcomes <- o })
	select {
	case o := <-outcomes:
		if o != "settled" {
			t.Fatalf("outcome = %s", o)
		}
	case <-ctx.Done():
		t.Fatal("the message was never handled")
	}
	cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) != 3 || len(r.committed) != 1 || r.committed[0].Offset != 7 {
		t.Fatalf("store calls = %d, commits = %d", len(s.seen), len(r.committed))
	}
}

// A message is not committed while it is still failing.
func TestRun_DoesNotCommitWhileFailing(t *testing.T) {
	errs := make([]error, 100)
	for i := range errs {
		errs[i] = domain.ErrStoreUnavailable
	}
	s := &fakeStore{errs: errs}
	r := &fakeReader{msgs: []kafka.Message{{Value: canonical(t, data())}}}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	statementevidence.Run(ctx, r, statementevidence.NewHandler(s, zap.NewNop()), zap.NewNop(), func(string) { t.Error("nothing should be observed") })
	if len(r.committed) != 0 {
		t.Fatalf("committed %d messages while the store was down", len(r.committed))
	}
}
