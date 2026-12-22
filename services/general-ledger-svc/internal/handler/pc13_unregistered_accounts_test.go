package handler_test

// Tracker PC-13 (CTO directive ZS-FIN-CTO-003 Q16): from the approved cut-over a posting to an account code the chart of
// accounts does not register is refused (account_not_registered), on the journal paths and in the eligibility answer;
// until then the bootstrap allowance stands.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	svcenvelope "zoiko.io/general-ledger-svc/internal/envelope"
	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

func pc13Router(s *stubStore, from time.Time, now time.Time) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	r.Use(svcenvelope.MiddlewareWithMode(svcenvelope.ServicePolicy(), svcenvelope.ModeObserve, nil))
	h := handler.New(s, &stubPublisher{}, &stubAuthZ{}, &stubClose{}, zap.NewNop()).
		WithRejectUnregisteredAccountsFrom(from).WithClock(func() time.Time { return now })
	handler.RegisterRoutes(r, h)
	return r
}

func TestPC13_UnregisteredCodesAreRefusedFromTheCutover(t *testing.T) {
	cutover := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		from, now time.Time
		code      int
	}{
		"off":                 {time.Time{}, cutover.AddDate(5, 0, 0), http.StatusCreated},
		"before the cut-over": {cutover, cutover.Add(-time.Second), http.StatusCreated},
		"at the cut-over":     {cutover, cutover, http.StatusUnprocessableEntity},
		"after the cut-over":  {cutover, cutover.AddDate(0, 1, 0), http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			r := pc13Router(newStubStore(), tc.from, tc.now)
			rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
			if rec.Code != tc.code {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body.String(), tc.code)
			}
			if tc.code == http.StatusUnprocessableEntity && !strings.Contains(rec.Body.String(), `"account_not_registered"`) {
				t.Fatalf("not the stable code: %s", rec.Body.String())
			}
		})
	}
}

// A registered, active account is unaffected by the cut-over; one unregistered line among registered ones is refused,
// and nothing is created.
func TestPC13_RegisteredAccountsPostAfterTheCutover(t *testing.T) {
	cutover := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	s := newStubStore()
	r := pc13Router(s, cutover, cutover.AddDate(0, 0, 1))
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "4000") {
		t.Fatalf("one unregistered line: %d %s", rec.Code, rec.Body.String())
	}
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "4000", AccountName: "Revenue", AccountType: domain.AccountTypeRevenue})
	if rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"); rec.Code != http.StatusCreated {
		t.Fatalf("both registered: %d %s", rec.Code, rec.Body.String())
	}
}

// The eligibility answer says so too, before and after.
func TestPC13_TheEligibilityAnswerFollowsTheCutover(t *testing.T) {
	cutover := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		now      time.Time
		eligible bool
	}{"before": {cutover.Add(-time.Hour), true}, "after": {cutover.Add(time.Hour), false}} {
		r := pc13Router(newStubStore(), cutover, tc.now)
		rec := doRequest(r, http.MethodGet, "/v1/chart-of-accounts/no-such/posting-eligibility", nil, "principal-1")
		var got domain.PostingEligibility
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusOK || got.Registered || got.Eligible != tc.eligible || got.Status != "UNREGISTERED" {
			t.Fatalf("%s: %d %+v", name, rec.Code, got)
		}
		if !tc.eligible && !strings.Contains(got.Reason, "not registered") {
			t.Fatalf("%s: reason %q", name, got.Reason)
		}
	}
}
