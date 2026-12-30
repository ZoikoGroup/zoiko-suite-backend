package postingresumer

// Tracker TR-05b3 (SPEC_DEVIATIONS B51): the resumer's decisions against a fake queue and a fake driver: what it claims,
// how each outcome is recorded and scheduled, what waits for a person, that a lost lease or a store failure is counted,
// that the overdue alert runs even when it is off, and that it stops with its context.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

type fakeStore struct {
	due          [][]domain.PostingWorkKey // one slice per DuePostingWork call; then empty
	dueErr       error
	claimable    map[string]*domain.PostingWork
	claimErr     error
	onClaim      func()
	claims       []string
	finished     map[string]domain.PostingWorkFinish
	finishOK     bool
	finishErr    error
	finishCtx    []error
	overdue      [][]domain.OverduePosting
	overdueErr   error
	overdueCalls int
}

func (s *fakeStore) DuePostingWork(context.Context, int) ([]domain.PostingWorkKey, error) {
	if s.dueErr != nil {
		return nil, s.dueErr
	}
	if len(s.due) == 0 {
		return nil, nil
	}
	k := s.due[0]
	s.due = s.due[1:]
	return k, nil
}

func (s *fakeStore) ClaimPostingWork(_ context.Context, k domain.PostingWorkKey, owner string, lease time.Duration) (*domain.PostingWork, error) {
	s.claims = append(s.claims, k.SubjectID+"@"+fmt.Sprint(lease))
	if s.onClaim != nil {
		s.onClaim()
	}
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	w := s.claimable[k.SubjectID]
	if w != nil {
		w.LeaseOwner = owner + "/claim"
	}
	return w, nil
}

func (s *fakeStore) FinishPostingWork(ctx context.Context, w *domain.PostingWork, f domain.PostingWorkFinish) (bool, error) {
	if s.finished == nil {
		s.finished = map[string]domain.PostingWorkFinish{}
	}
	s.finished[w.SubjectID] = f
	s.finishCtx = append(s.finishCtx, ctx.Err())
	return s.finishOK, s.finishErr
}

func (s *fakeStore) AlertOverduePostings(context.Context, time.Duration, int) ([]domain.OverduePosting, error) {
	s.overdueCalls++
	if len(s.overdue) == 0 {
		return nil, s.overdueErr
	}
	o := s.overdue[0]
	s.overdue = s.overdue[1:]
	return o, s.overdueErr
}

type fakeDriver struct {
	transferErr map[string]error
	ret         map[string]*domain.TransferReturn
	retErr      map[string]error
	calls       []string
	deadline    bool
}

func (d *fakeDriver) ResumeTransferPosting(ctx context.Context, tenantID, transferID string) error {
	_, d.deadline = ctx.Deadline()
	d.calls = append(d.calls, "transfer:"+tenantID+":"+transferID)
	return d.transferErr[transferID]
}

func (d *fakeDriver) RetryReturnCorrection(_ context.Context, tenantID, transferID, returnID, actor string) (*domain.TransferReturn, error) {
	d.calls = append(d.calls, "return:"+tenantID+":"+transferID+":"+returnID+":"+actor)
	return d.ret[returnID], d.retErr[returnID]
}

var testCfg = Config{Enabled: true, Interval: time.Second, OverdueAfter: 24 * time.Hour, RetryBase: time.Minute, RetryMax: time.Hour}

func newTest(s *fakeStore, d *fakeDriver, cfg Config) (*Resumer, *Metrics) {
	m := NewMetrics(prometheus.NewRegistry())
	r := New(s, d, cfg, m, zap.NewNop())
	r.jitter = func() float64 { return 0 }
	return r, m
}

func transferWork(id string, attempts int) *domain.PostingWork {
	return &domain.PostingWork{PostingWorkKey: domain.PostingWorkKey{TenantID: "t-1", Kind: domain.PostingWorkTransfer, SubjectID: id},
		TransferID: id, Attempts: attempts}
}

func returnWork(id, actor string, attempts int) *domain.PostingWork {
	return &domain.PostingWork{PostingWorkKey: domain.PostingWorkKey{TenantID: "t-1", Kind: domain.PostingWorkReturn, SubjectID: id},
		TransferID: "tr-" + id, AccountableActor: actor, Attempts: attempts}
}

func keys(ws ...*domain.PostingWork) []domain.PostingWorkKey {
	var out []domain.PostingWorkKey
	for _, w := range ws {
		out = append(out, w.PostingWorkKey)
	}
	return out
}

func TestTR05b3_EachOutcomeIsRecordedAndScheduled(t *testing.T) {
	works := []*domain.PostingWork{
		transferWork("done", 0),
		transferWork("outage", 2),
		transferWork("held", 5),
		transferWork("unknown", 0),
		returnWork("reconciled", "p-1", 0),
		returnWork("again", "p-1", 1),
		returnWork("person", "p-1", 0),
		returnWork("denied", "p-1", 0),
		returnWork("nobody", "", 0),
		returnWork("authz-down", "p-1", 0),
		{PostingWorkKey: domain.PostingWorkKey{TenantID: "t-1", Kind: "ODD", SubjectID: "odd"}},
	}
	s := &fakeStore{due: [][]domain.PostingWorkKey{keys(works...)}, claimable: map[string]*domain.PostingWork{}, finishOK: true}
	for _, w := range works {
		s.claimable[w.SubjectID] = w
	}
	d := &fakeDriver{
		transferErr: map[string]error{
			"outage":  fmt.Errorf("%w: down", domain.ErrWorkloadIdentityUnavailable),
			"held":    fmt.Errorf("%w: no date", domain.ErrBankValueDateRequired),
			"unknown": errors.New("connection refused"),
		},
		ret: map[string]*domain.TransferReturn{
			"reconciled": {Status: domain.ReturnReconciled},
			"again":      {Status: domain.ReturnCorrectionPending, CorrectionPendingReason: domain.PendingGLUnavailable, CorrectionPendingDetail: "gl down"},
			"person":     {Status: domain.ReturnCorrectionPending, CorrectionPendingReason: domain.PendingPeriodClosed, CorrectionPendingDetail: "closed"},
		},
		retErr: map[string]error{
			"denied":     domain.ErrAuthorizationDenied,
			"nobody":     domain.ErrNoAccountableActor,
			"authz-down": domain.ErrAuthzServiceUnavailable,
		},
	}
	r, m := newTest(s, d, testCfg)
	r.PassOnce(context.Background())
	want := map[string]domain.PostingWorkFinish{
		"done":       {Outcome: "completed", Delay: time.Hour},
		"outage":     {Outcome: "workload_identity_unavailable", Detail: "workload identity unavailable: down", Delay: 4 * time.Minute / 2},
		"held":       {Outcome: "bank_value_date_required", Delay: time.Hour},
		"unknown":    {Outcome: "unavailable", Detail: "connection refused", Delay: 30 * time.Second},
		"reconciled": {Outcome: "reconciled", Delay: time.Hour},
		"again":      {Outcome: "pending_gl_unavailable", Detail: "gl down", Delay: time.Minute},
		"person":     {Outcome: "pending_period_closed", Detail: "closed", Delay: time.Hour, Wait: true},
		"denied":     {Outcome: "accountable_actor_not_authorized", Detail: domain.ErrAuthorizationDenied.Error(), Delay: time.Hour, Wait: true},
		"nobody":     {Outcome: "no_accountable_actor", Detail: domain.ErrNoAccountableActor.Error(), Delay: time.Hour, Wait: true},
		"authz-down": {Outcome: "authz_unavailable", Detail: domain.ErrAuthzServiceUnavailable.Error(), Delay: 30 * time.Second},
		"odd":        {Outcome: "unknown_kind", Detail: "ODD", Delay: time.Hour},
	}
	for id, w := range want {
		got := s.finished[id]
		if id == "outage" || id == "held" || id == "denied" || id == "authz-down" || id == "nobody" {
			// The detail is the error's text, whatever it says.
			w.Detail = got.Detail
		}
		if got != w {
			t.Errorf("%s: got %+v, want %+v", id, got, w)
		}
	}
	if got := strings.Join(d.calls, ","); !strings.Contains(got, "transfer:t-1:done") || !strings.Contains(got, "return:t-1:tr-again:again:p-1") {
		t.Fatalf("calls %s", got)
	}
	if !d.deadline {
		t.Fatal("an attempt ran without a deadline")
	}
	if !strings.Contains(strings.Join(s.claims, ","), "done@2m0s") {
		t.Fatalf("claims %v", s.claims)
	}
	if n := value(m.Attempts.WithLabelValues(domain.PostingWorkTransfer, "completed")); n != 1 {
		t.Fatalf("completed counted %v", n)
	}
	if n := value(m.Attempts.WithLabelValues(domain.PostingWorkReturn, "pending_period_closed")); n != 1 {
		t.Fatalf("pending counted %v", n)
	}
}

// Work taken by another instance meanwhile is skipped; a batch that fills is followed by another scan.
func TestTR05b3_UnclaimableWorkIsSkippedAndFullBatchesRescan(t *testing.T) {
	first := make([]domain.PostingWorkKey, batch)
	for i := range first {
		first[i] = domain.PostingWorkKey{TenantID: "t-1", Kind: domain.PostingWorkTransfer, SubjectID: fmt.Sprint("x", i)}
	}
	w := transferWork("last", 0)
	s := &fakeStore{due: [][]domain.PostingWorkKey{first, keys(w)}, claimable: map[string]*domain.PostingWork{"last": w}, finishOK: true}
	d := &fakeDriver{}
	r, _ := newTest(s, d, testCfg)
	r.PassOnce(context.Background())
	if len(s.claims) != batch+1 || fmt.Sprint(d.calls) != "[transfer:t-1:last]" || len(s.finished) != 1 {
		t.Fatalf("claims %d calls %v finished %v", len(s.claims), d.calls, s.finished)
	}
}

// Store failures and a lost lease are counted and stop nothing else.
func TestTR05b3_FailuresAreCounted(t *testing.T) {
	w := transferWork("a", 0)
	for name, c := range map[string]struct {
		s     *fakeStore
		fails float64
	}{
		"due scan":   {&fakeStore{dueErr: errors.New("db")}, 1},
		"claim":      {&fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimErr: errors.New("db")}, 1},
		"finish":     {&fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w}, finishErr: errors.New("db")}, 1},
		"lost lease": {&fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w}}, 1},
		"overdue":    {&fakeStore{overdueErr: errors.New("db")}, 1},
		"none":       {&fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w}, finishOK: true}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r, m := newTest(c.s, &fakeDriver{}, testCfg)
			r.PassOnce(context.Background())
			if n := value(m.Failures); n != c.fails {
				t.Fatalf("failures %v", n)
			}
		})
	}
}

// Off, it alerts overdue transfers and attempts nothing.
func TestTR05b3_OffItStillAlerts(t *testing.T) {
	w := transferWork("a", 0)
	s := &fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w}, finishOK: true,
		overdue: [][]domain.OverduePosting{{{TenantID: "t-1", TransferID: "a"}, {TenantID: "t-2", TransferID: "b"}}}}
	d := &fakeDriver{}
	cfg := testCfg
	cfg.Enabled = false
	r, m := newTest(s, d, cfg)
	r.PassOnce(context.Background())
	if len(s.claims) != 0 || len(d.calls) != 0 {
		t.Fatalf("attempted while off: claims %v calls %v", s.claims, d.calls)
	}
	if n := value(m.OverdueAlerts); n != 2 {
		t.Fatalf("alerts counted %v", n)
	}
}

// A full overdue batch is followed by another pass.
func TestTR05b3_AFullOverdueBatchIsFollowedByAnother(t *testing.T) {
	full := make([]domain.OverduePosting, batch)
	s := &fakeStore{overdue: [][]domain.OverduePosting{full, {{TransferID: "z"}}}}
	r, m := newTest(s, &fakeDriver{}, testCfg)
	r.PassOnce(context.Background())
	if s.overdueCalls != 2 || value(m.OverdueAlerts) != batch+1 {
		t.Fatalf("calls %d alerts %v", s.overdueCalls, value(m.OverdueAlerts))
	}
}

// Stopping: nothing more is claimed, an attempt cut off by shutdown is not recorded (its lease lapses), and Run returns.
func TestTR05b3_ItStopsWithItsContext(t *testing.T) {
	w := transferWork("a", 0)
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStore{due: [][]domain.PostingWorkKey{keys(w, transferWork("b", 0))}, claimable: map[string]*domain.PostingWork{"a": w}, finishOK: true}
	d := &cancellingDriver{cancel: cancel}
	r, _ := newTest(s, &fakeDriver{}, testCfg)
	r.driver = d
	r.PassOnce(ctx)
	if len(s.claims) != 1 || len(s.finished) != 0 {
		t.Fatalf("claims %v finished %v", s.claims, s.finished)
	}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	if value(r.metrics.Failures) != 0 {
		t.Fatal("shutdown was counted as a failure")
	}
}

type cancellingDriver struct{ cancel func() }

func (d *cancellingDriver) ResumeTransferPosting(context.Context, string, string) error {
	d.cancel()
	return context.Canceled
}

func (d *cancellingDriver) RetryReturnCorrection(context.Context, string, string, string, string) (*domain.TransferReturn, error) {
	return nil, nil
}

// The finish is recorded even when the attempt used up its own deadline.
func TestTR05b3_TheFinishOutlivesTheAttemptsDeadline(t *testing.T) {
	w := transferWork("a", 0)
	s := &fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w}, finishOK: true}
	d := &fakeDriver{transferErr: map[string]error{"a": context.DeadlineExceeded}}
	r, _ := newTest(s, d, testCfg)
	r.PassOnce(context.Background())
	if f := s.finished["a"]; f.Outcome != "timeout" || s.finishCtx[0] != nil {
		t.Fatalf("finish %+v ctx %v", f, s.finishCtx)
	}
}

func TestTR05b3_NewNamesItsInstance(t *testing.T) {
	a := New(&fakeStore{}, &fakeDriver{}, testCfg, nil, zap.NewNop())
	b := New(&fakeStore{}, &fakeDriver{}, testCfg, nil, zap.NewNop())
	if a.owner == "" || a.owner == b.owner || strings.Count(a.owner, "/") != 2 || a.metrics == nil {
		t.Fatalf("owners %q %q", a.owner, b.owner)
	}
	// Nil metrics count nothing and do not panic.
	w := transferWork("a", 0)
	a.store = &fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimable: map[string]*domain.PostingWork{"a": w},
		overdue: [][]domain.OverduePosting{{{TransferID: "o"}}}, dueErr: nil}
	a.PassOnce(context.Background())
}

// A store call failing because the process is stopping is not a failure.
func TestTR05b3_ShutdownErrorsAreNotFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := transferWork("a", 0)
	s := &fakeStore{due: [][]domain.PostingWorkKey{keys(w)}, claimErr: context.Canceled, onClaim: cancel}
	r, m := newTest(s, &fakeDriver{}, testCfg)
	r.PassOnce(ctx)
	if n := value(m.Failures); n != 0 || len(s.claims) != 1 {
		t.Fatalf("failures %v claims %v", n, s.claims)
	}
}

// value reads a counter (as stalewatch's tests do).
func value(c prometheus.Counter) float64 {
	m := &dto.Metric{}
	if err := c.Write(m); err != nil {
		panic(err)
	}
	return m.GetCounter().GetValue()
}
