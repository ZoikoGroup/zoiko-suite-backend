package workforcehandoff

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/workerctx"
)

type fakeWorkers struct {
	wc     domain.WorkerContext
	err    error
	calls  int
	caller workerctx.Caller
	worker string
	entity string
	asOf   string
}

func (f *fakeWorkers) Validate(_ context.Context, c workerctx.Caller, w, e, asOf string) (domain.WorkerContext, error) {
	f.calls++
	f.caller, f.worker, f.entity, f.asOf = c, w, e, asOf
	return f.wc, f.err
}

type fakeAcker struct {
	out Outcome
	err error
	got []Answer
}

func (f *fakeAcker) Acknowledge(_ context.Context, a Answer) (Outcome, error) {
	f.got = append(f.got, a)
	return f.out, f.err
}

const emp = "11111111-1111-4111-8111-111111111111"

func requested(attempt, version int) []byte {
	b, _ := json.Marshal(map[string]any{
		"event_type": "workforce.handoff.requested", "tenant_id": "T1", "legal_entity_id": "E1", "correlation_id": "c-1",
		"payload": map[string]any{
			"handoff_id": "h-1", "employee_id": emp, "destination": "PAYROLL", "attempt": attempt,
			"resulting_version": version, "occurred_at": "2026-12-05T16:40:00Z",
		},
	})
	return b
}

func proc(w *fakeWorkers, a *fakeAcker) *Processor {
	return &Processor{Workers: w, Acker: a, Principal: "payroll-run-svc", Log: zap.NewNop()}
}

func TestOtherEventsAndDestinationsAreNotAnswered(t *testing.T) {
	w, a := &fakeWorkers{}, &fakeAcker{}
	p := proc(w, a)
	for _, msg := range []string{
		`{"event_type":"workforce.action.registered","tenant_id":"T1"}`,
		`{"event_type":"workforce.handoff.acknowledged","tenant_id":"T1","payload":{"destination":"PAYROLL"}}`,
		`{"event_type":"workforce.handoff.requested","tenant_id":"T1","legal_entity_id":"E1","payload":{"handoff_id":"h","employee_id":"e","destination":"TIME","resulting_version":1}}`,
		`not json`,
	} {
		if p.Process(context.Background(), []byte(msg)) != Commit {
			t.Errorf("%q should be committed and ignored", msg)
		}
	}
	if w.calls != 0 || len(a.got) != 0 {
		t.Fatal("nothing outside a payroll handoff request may trigger a check or an answer")
	}
}

func TestMissingIdentifiersAreSkippedNotRetriedForever(t *testing.T) {
	w, a := &fakeWorkers{}, &fakeAcker{}
	msg := `{"event_type":"workforce.handoff.requested","tenant_id":"T1","legal_entity_id":"E1","payload":{"handoff_id":"h","destination":"PAYROLL","resulting_version":1}}`
	if proc(w, a).Process(context.Background(), []byte(msg)) != Commit || w.calls != 0 || len(a.got) != 0 {
		t.Fatal("a request with no employee cannot be answered and must not loop")
	}
}

func TestValidWorkerIsAccepted(t *testing.T) {
	w := &fakeWorkers{wc: domain.WorkerContext{Valid: true}}
	a := &fakeAcker{out: Recorded}
	if proc(w, a).Process(context.Background(), requested(1, 1)) != Commit {
		t.Fatal("a recorded answer is committed")
	}
	if w.worker != emp || w.entity != "E1" || w.asOf != "2026-12-05" ||
		w.caller.TenantID != "T1" || w.caller.PrincipalID != "payroll-run-svc" || w.caller.LegalEntityID != "E1" {
		t.Fatalf("the worker check must run for the event's worker, entity and date as the service: %+v %s %s %s", w.caller, w.worker, w.entity, w.asOf)
	}
	if len(a.got) != 1 {
		t.Fatalf("one answer expected, got %d", len(a.got))
	}
	g := a.got[0]
	if !g.Accepted || g.AckRef != AckRefValid || g.ReasonCode != "" || g.ExpectedVersion != 1 ||
		g.HandoffID != "h-1" || g.TenantID != "T1" || g.LegalEntityID != "E1" || g.CorrelationID != "c-1" {
		t.Fatalf("answer: %+v", g)
	}
	if g.IdempotencyKey != "payroll-handoff-ack:h-1:1" {
		t.Fatalf("idempotency key: %s", g.IdempotencyKey)
	}
}

func TestRetryAttemptIsAFreshCommand(t *testing.T) {
	w := &fakeWorkers{wc: domain.WorkerContext{Valid: true}}
	a := &fakeAcker{out: Recorded}
	p := proc(w, a)
	p.Process(context.Background(), requested(1, 1))
	p.Process(context.Background(), requested(1, 1)) // redelivery of the same message
	p.Process(context.Background(), requested(2, 3)) // the register's retry
	if a.got[0].IdempotencyKey != a.got[1].IdempotencyKey {
		t.Fatal("a redelivery must reuse the key so the answer is recorded once")
	}
	if a.got[2].IdempotencyKey == a.got[0].IdempotencyKey || a.got[2].ExpectedVersion != 3 {
		t.Fatalf("a retry attempt is a new command against the new version: %+v", a.got[2])
	}
}

func TestInvalidWorkerIsRejectedWithAFixedCode(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"WORKER_NOT_FOUND", "WORKER_NOT_FOUND"},
		{"", "WORKER_CONTEXT_INVALID"},
		{"Jane Doe has no contract", "WORKER_CONTEXT_INVALID"}, // free text is never forwarded
		{"lower_case", "LOWER_CASE"},
		{strings.Repeat("X", 65), "WORKER_CONTEXT_INVALID"},
	} {
		w := &fakeWorkers{wc: domain.WorkerContext{Valid: false, Reason: tc.reason}}
		a := &fakeAcker{out: Recorded}
		if proc(w, a).Process(context.Background(), requested(1, 1)) != Commit {
			t.Fatal("a recorded rejection is committed")
		}
		g := a.got[0]
		if g.Accepted || g.ReasonCode != tc.want || g.AckRef != "" {
			t.Errorf("reason %q: got %+v, want code %s", tc.reason, g, tc.want)
		}
	}
}

func TestUnavailableWorkerCheckIsNeitherAcceptNorReject(t *testing.T) {
	w := &fakeWorkers{err: domain.ErrSourceUnavailable}
	a := &fakeAcker{out: Recorded}
	if proc(w, a).Process(context.Background(), requested(1, 1)) != Again {
		t.Fatal("an unanswered check must be retried")
	}
	if len(a.got) != 0 {
		t.Fatal("no answer may be sent when the worker could not be checked")
	}
}

func TestAnswerOutcomesDecideWhetherToCommit(t *testing.T) {
	for _, tc := range []struct {
		out  Outcome
		want Disposition
	}{{Recorded, Commit}, {Stale, Commit}, {Refused, Commit}, {Retry, Again}} {
		w := &fakeWorkers{wc: domain.WorkerContext{Valid: true}}
		a := &fakeAcker{out: tc.out, err: errors.New("x")}
		if got := proc(w, a).Process(context.Background(), requested(1, 1)); got != tc.want {
			t.Errorf("outcome %v: got %v want %v", tc.out, got, tc.want)
		}
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   Outcome
	}{
		{200, `{}`, Recorded},
		{404, `{"error_code":"handoff_not_found"}`, Stale},
		{409, `{"error_code":"version_conflict"}`, Stale},
		{409, `{"error_code":"handoff_invalid_transition"}`, Stale},
		{403, `{"error_code":"forbidden"}`, Retry},
		{403, `{"error_code":"separation_of_duties"}`, Refused},
		{400, `{"error_code":"invalid_acknowledgement"}`, Refused},
		{422, `{"error_code":"idempotency_key_reuse"}`, Refused},
		{503, `{"error_code":"authz_unavailable"}`, Retry},
		{500, `oops`, Retry},
	} {
		if got, _ := classify(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("%d %s: got %v want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestAckClientSendsTheServiceIdentityAndAnswer(t *testing.T) {
	var gotPath string
	var gotHdr http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotHdr = r.URL.Path, r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewAckClient(srv.URL+"/", "payroll-run-svc", nil)
	out, err := c.Acknowledge(context.Background(), Answer{
		TenantID: "T1", LegalEntityID: "E1", HandoffID: "h-1", ExpectedVersion: 3, Accepted: true,
		AckRef: AckRefValid, IdempotencyKey: "k-1", CorrelationID: "c-1",
	})
	if err != nil || out != Recorded {
		t.Fatalf("%v %v", out, err)
	}
	if gotPath != "/v1/workforce/handoffs/h-1/acknowledge" {
		t.Fatalf("path %s", gotPath)
	}
	for k, v := range map[string]string{
		"X-Tenant-Id": "T1", "X-Principal-Id": "payroll-run-svc", "X-Legal-Entity-Id": "E1",
		"Idempotency-Key": "k-1", "X-Correlation-Id": "c-1", "X-Source-Channel": "system",
	} {
		if gotHdr.Get(k) != v {
			t.Errorf("header %s = %q, want %q", k, gotHdr.Get(k), v)
		}
	}
	if gotHdr.Get("X-Request-Id") == "" || gotHdr.Get("X-Purpose-Context") == "" {
		t.Error("the envelope needs a request id and a purpose")
	}
	if gotBody["outcome"] != "ACCEPTED" || gotBody["ack_ref"] != AckRefValid || gotBody["expected_version"] != float64(3) {
		t.Fatalf("body %v", gotBody)
	}
	if _, has := gotBody["reason_code"]; has {
		t.Fatal("an acceptance carries no reason code")
	}
	// A rejection carries its code and no ack_ref.
	_, _ = c.Acknowledge(context.Background(), Answer{TenantID: "T1", LegalEntityID: "E1", HandoffID: "h-1", ExpectedVersion: 1, ReasonCode: "WORKER_NOT_FOUND", IdempotencyKey: "k-2"})
	if gotBody["outcome"] != "REJECTED" || gotBody["reason_code"] != "WORKER_NOT_FOUND" {
		t.Fatalf("rejection body %v", gotBody)
	}
	// An unreachable register is a retry, not a refusal.
	srv.Close()
	if out, _ := c.Acknowledge(context.Background(), Answer{HandoffID: "h-1", ExpectedVersion: 1, Accepted: true}); out != Retry {
		t.Fatalf("unreachable: %v", out)
	}
}

// fakeSource feeds a fixed list and records commits in order.
type fakeSource struct {
	msgs      [][]byte
	i         int
	committed []int
	cancel    context.CancelFunc
}

func (f *fakeSource) Fetch(ctx context.Context) (Message, error) {
	if f.i >= len(f.msgs) {
		f.cancel() // nothing left: stop the loop
		<-ctx.Done()
		return Message{}, ctx.Err()
	}
	m := Message{Value: f.msgs[f.i], Raw: f.i}
	f.i++
	return m, nil
}
func (f *fakeSource) Commit(_ context.Context, m Message) error {
	f.committed = append(f.committed, m.Raw.(int))
	return nil
}
func (f *fakeSource) Close() error { return nil }

// flakyWorkers is unavailable for the first n calls.
type flakyWorkers struct {
	failFirst int
	calls     int
}

func (f *flakyWorkers) Validate(context.Context, workerctx.Caller, string, string, string) (domain.WorkerContext, error) {
	f.calls++
	if f.calls <= f.failFirst {
		return domain.WorkerContext{}, domain.ErrSourceUnavailable
	}
	return domain.WorkerContext{Valid: true}, nil
}

func TestRunCommitsOnlyAfterTheAnswerIsRecorded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	src := &fakeSource{msgs: [][]byte{requested(1, 1), []byte(`{"event_type":"workforce.action.registered"}`)}, cancel: cancel}
	w := &flakyWorkers{failFirst: 2} // the first message is retried twice before it can be answered
	a := &fakeAcker{out: Recorded}
	p := &Processor{Workers: w, Acker: a, Principal: "payroll-run-svc", Log: zap.NewNop()}
	Run(ctx, src, p, time.Millisecond, 4*time.Millisecond)
	if w.calls != 3 {
		t.Fatalf("the unavailable check should be retried until it answers: %d calls", w.calls)
	}
	if len(a.got) != 1 {
		t.Fatalf("exactly one answer expected: %d", len(a.got))
	}
	if len(src.committed) != 2 || src.committed[0] != 0 || src.committed[1] != 1 {
		t.Fatalf("both messages are committed, in order, after being handled: %v", src.committed)
	}
}

func TestRunStopsWhileRetryingWithoutCommitting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	src := &fakeSource{msgs: [][]byte{requested(1, 1)}, cancel: cancel}
	w := &flakyWorkers{failFirst: 1 << 30} // never available
	p := &Processor{Workers: w, Acker: &fakeAcker{out: Recorded}, Principal: "p", Log: zap.NewNop()}
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	done := make(chan struct{})
	go func() { Run(ctx, src, p, time.Millisecond, 2*time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run must stop when its context ends, even mid-retry")
	}
	if len(src.committed) != 0 {
		t.Fatal("a message that was never answered must not be committed")
	}
}
