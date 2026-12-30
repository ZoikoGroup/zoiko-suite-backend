package handler_test

// Tracker TR-16b: a settled cross-entity transfer's journal goes into the period accounting-period-svc (REF-05)
// assigns to the settlement date, and nowhere else.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// periodRecorder is ledgerCallRecorder with a scripted accounting-period-svc and general-ledger-svc.
type periodRecorder struct {
	ledgerCallRecorder
	period      domain.PostingPeriod
	periodErr   error
	resolved    []string // "entity date"
	postedWith  []domain.PostingPeriod
	postErr     error
	currencies  []string
	lookups     int
	found       string
	lookupErr   error
	resolveCall int
}

func (c *periodRecorder) ResolvePostingPeriod(ctx context.Context, tenantID, legalEntityID string, date time.Time) (domain.PostingPeriod, error) {
	c.resolveCall++
	c.resolved = append(c.resolved, legalEntityID+" "+date.Format(time.RFC3339))
	return c.period, c.periodErr
}

func (c *periodRecorder) PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, _ *domain.PostingLineage) (string, error) {
	if c.postErr != nil {
		return "", c.postErr
	}
	c.postedWith = append(c.postedWith, period)
	c.currencies = append(c.currencies, currency)
	return "journal-1", nil
}

func (c *periodRecorder) FindTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, transferID string) (string, bool, error) {
	c.lookups++
	if c.lookupErr != nil {
		return "", false, c.lookupErr
	}
	return c.found, c.found != "", nil
}

// tr16bSettled is a settled, authorized cross-entity transfer that BNK-06 has already accepted (SUBMITTED), settled
// one second before midnight UTC on the last day of a fiscal year.
func tr16bSettled(s *mockStore) *domain.TreasuryTransfer {
	tr := tr05aCrossEntity(s, domain.TransferSubmitted)
	tr.PaymentAttemptID = "attempt-1"
	settled := time.Date(2027, 3, 31, 23, 59, 59, 0, time.UTC)
	tr.SettledAt = &settled
	return tr
}

func tr16bExecute(t *testing.T, s *mockStore, tc *periodRecorder) (int, string) {
	t.Helper()
	r := newTransferRouter(s, &mockAuthz{allowed: true}, tc)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr.Code, body.Error
}

var tr16bOpen = domain.PostingPeriod{Key: "FY27-P12", Date: "2027-03-31", State: "OPEN", PostingAllowed: true}

func TestTR16b_TheJournalGoesIntoTheSettlementDatesPeriod(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	tc := &periodRecorder{period: tr16bOpen}
	if code, e := tr16bExecute(t, s, tc); code != http.StatusOK {
		t.Fatalf("execute: %d %s", code, e)
	}
	// The paying entity's period, asked for on the settlement's day (not the day Execute ran).
	if len(tc.resolved) != 1 || tc.resolved[0] != "ent-123 2027-03-31T00:00:00Z" {
		t.Fatalf("resolved %v", tc.resolved)
	}
	if len(tc.postedWith) != 1 || tc.postedWith[0] != tr16bOpen || tc.currencies[0] != "USD" {
		t.Fatalf("posted with %v %v, want the resolved period and the transfer's currency", tc.postedWith, tc.currencies)
	}
	if tc.lookups != 0 {
		t.Fatalf("an open period needs no lookup, did %d", tc.lookups)
	}
	got := s.transfers["t1"]
	if got.Status != domain.TransferCompleted || got.SourceJournalID != "journal-1" {
		t.Fatalf("transfer %s journal %q", got.Status, got.SourceJournalID)
	}
}

// A closed, missing or ambiguous period refuses: nothing posted, the transfer stays where it was, and Execute can be
// called again once the Controller reopens the period.
func TestTR16b_APeriodThatDoesNotAcceptTheJournalRefuses(t *testing.T) {
	cases := map[string]*periodRecorder{
		"hard closed": {period: domain.PostingPeriod{Key: "FY27-P12", Date: "2027-03-31", State: "HARD_CLOSED", PostingAllowed: false, Reason: "HARD_CLOSED"}},
		"no period":   {periodErr: fmt.Errorf("%w: none", domain.ErrAccountingPeriodNotOpen)},
		"ambiguous":   {periodErr: fmt.Errorf("%w: several", domain.ErrAccountingPeriodNotOpen)},
		"ledger refuses the period": {period: tr16bOpen,
			postErr: fmt.Errorf("%w: general-ledger-svc refused the posting (period_locked)", domain.ErrAccountingPeriodNotOpen)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr16bSettled(s)
			if code, e := tr16bExecute(t, s, tc); code != http.StatusConflict || e != "accounting_period_not_open" {
				t.Fatalf("execute: %d %s, want 409 accounting_period_not_open", code, e)
			}
			if len(tc.postedWith) != 0 || len(tc.pairings) != 0 {
				t.Fatalf("posted %v paired %v", tc.postedWith, tc.pairings)
			}
			if got := s.transfers["t1"]; got.Status != domain.TransferSubmitted || got.SourceJournalID != "" {
				t.Fatalf("transfer moved: %s %q", got.Status, got.SourceJournalID)
			}
			// Reopened: the same Execute posts it, into the same period.
			tc.period, tc.periodErr, tc.postErr = tr16bOpen, nil, nil
			if code, e := tr16bExecute(t, s, tc); code != http.StatusOK {
				t.Fatalf("execute after reopen: %d %s", code, e)
			}
			if len(tc.postedWith) != 1 || tc.postedWith[0].Key != "FY27-P12" || s.transfers["t1"].Status != domain.TransferCompleted {
				t.Fatalf("after reopen: posted %v status %s", tc.postedWith, s.transfers["t1"].Status)
			}
		})
	}
}

// The journal was committed, but not recorded here before the period closed (a crash, a lost response): the
// committed journal is recorded and paired, never refused and never posted a second time.
func TestTR16b_AJournalPostedBeforeThePeriodClosedIsRecorded(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	tc := &periodRecorder{period: domain.PostingPeriod{Key: "FY27-P12", Date: "2027-03-31", State: "HARD_CLOSED"}, found: "journal-before-close"}
	if code, e := tr16bExecute(t, s, tc); code != http.StatusOK {
		t.Fatalf("execute: %d %s", code, e)
	}
	got := s.transfers["t1"]
	if len(tc.postedWith) != 0 || tc.lookups != 1 || got.SourceJournalID != "journal-before-close" || got.Status != domain.TransferCompleted {
		t.Fatalf("posted %v lookups %d journal %q status %s", tc.postedWith, tc.lookups, got.SourceJournalID, got.Status)
	}
	if len(tc.pairings) != 1 || tc.pairings[0] != "journal-before-close" {
		t.Fatalf("paired %v", tc.pairings)
	}
}

// Not knowing is not permission: no answer from accounting-period-svc, or from the lookup, posts nothing.
func TestTR16b_NoAnswerPostsNothing(t *testing.T) {
	cases := map[string]struct {
		tc   *periodRecorder
		code string
	}{
		"period service down": {&periodRecorder{periodErr: domain.ErrAccountingPeriodUnavailable}, "accounting_period_unavailable"},
		"lookup fails": {&periodRecorder{period: domain.PostingPeriod{Key: "FY27-P12", State: "HARD_CLOSED"},
			lookupErr: domain.ErrGLServiceUnavailable}, "dependency_unavailable"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr16bSettled(s)
			if code, e := tr16bExecute(t, s, c.tc); code != http.StatusServiceUnavailable || e != c.code {
				t.Fatalf("execute: %d %s, want 503 %s", code, e, c.code)
			}
			if len(c.tc.postedWith) != 0 || s.transfers["t1"].Status != domain.TransferSubmitted {
				t.Fatalf("posted %v status %s", c.tc.postedWith, s.transfers["t1"].Status)
			}
		})
	}
}

// Before settlement nothing is resolved either (T8): the period is the settlement's, not the submission's.
func TestTR16b_NoPeriodIsResolvedBeforeSettlement(t *testing.T) {
	s := newMockStore()
	tr := tr16bSettled(s)
	tr.SettledAt = nil
	tc := &periodRecorder{period: tr16bOpen}
	if code, e := tr16bExecute(t, s, tc); code != http.StatusOK {
		t.Fatalf("execute: %d %s", code, e)
	}
	if tc.resolveCall != 0 || len(tc.postedWith) != 0 {
		t.Fatalf("resolved %d times, posted %v before settlement", tc.resolveCall, tc.postedWith)
	}
}
