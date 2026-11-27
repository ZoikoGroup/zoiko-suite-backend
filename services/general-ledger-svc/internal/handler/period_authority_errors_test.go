package handler_test

// REF-05 enforcement (PERIOD_GATE_MODE=enforce) refusals as GL's callers see them: definitive
// refusals are 412/409 and must not be retried, "could not confirm" is 503.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/handler"
	"zoiko.io/general-ledger-svc/internal/kernel"
)

func TestJournalCreate_PeriodAuthorityRefusals(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrPeriodNotRegistered, http.StatusPreconditionFailed, "period_not_registered"},
		{domain.ErrPeriodAmbiguous, http.StatusConflict, "period_ambiguous"},
		{fmt.Errorf("%w (TIMEOUT)", domain.ErrPeriodAuthorityUnavailable), http.StatusServiceUnavailable, "period_authority_unavailable"},
		{domain.ErrPostingDateRequired, http.StatusInternalServerError, "period_check_undated"},
		{fmt.Errorf("%w (accounting-period-svc: RECLOSED, PERIOD_RECLOSED)", domain.ErrPeriodHardClosed), http.StatusPreconditionFailed, "period_locked"},
	} {
		t.Run(c.code, func(t *testing.T) {
			s := newStubStore()
			r := newSoftCloseRouter(s, &stubClose{err: c.err}, &recordingAuthZ{})
			rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
			if rec.Code != c.status || !strings.Contains(rec.Body.String(), `"error":"`+c.code+`"`) {
				t.Fatalf("want %d %s, got %d %s", c.status, c.code, rec.Code, rec.Body.String())
			}
			if len(s.journals) != 0 {
				t.Fatal("a refused journal must not be stored")
			}
		})
	}
}

func TestKernelGate_PeriodRefusalCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{domain.ErrPeriodNotRegistered, "PERIOD_NOT_REGISTERED"},
		{domain.ErrPeriodAmbiguous, "PERIOD_AMBIGUOUS"},
		{domain.ErrPeriodAuthorityUnavailable, "PERIOD_SERVICE_UNAVAILABLE"},
		// A kernel posting is not a close journal: close review is a definite refusal, not "unavailable".
		{domain.ErrCloseJournalsOnly, "PERIOD_CLOSED"},
		{domain.ErrPeriodHardClosed, "PERIOD_CLOSED"},
	} {
		g := handler.ClosePeriodGate{Close: &stubClose{err: c.err}, Authz: &recordingAuthZ{}}
		err := g.CheckPostable(context.Background(), "t-1", "le-1", "2026-07", time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC), false, "", "p-1")
		var exc *kernel.Exception
		if !errors.As(err, &exc) || exc.Code != c.code {
			t.Errorf("%v: want kernel code %s, got %v", c.err, c.code, err)
		}
	}
}
