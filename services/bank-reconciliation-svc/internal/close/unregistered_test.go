package close

// financial-close-svc answers a period it has no record of with close_status UNREGISTERED: nothing is posted into it
// (REF-05, no silent fallback). A 404 is a misrouted call and an unknown status is refused; neither reads as open.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func TestCheckPeriodOpen_OnlyOpenIsOpen(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"open", 200, `{"close_status":"OPEN"}`, nil},
		{"locked", 200, `{"close_status":"LOCKED"}`, domain.ErrPeriodLocked},
		{"unregistered", 200, `{"close_status":"UNREGISTERED"}`, domain.ErrPeriodNotRegistered},
		{"unknown status", 200, `{"close_status":"SOMETHING_NEW"}`, domain.ErrCloseServiceUnavailable},
		{"empty status", 200, `{}`, domain.ErrCloseServiceUnavailable},
		{"404 is misrouted, not open", 404, ``, domain.ErrCloseServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			err := NewHTTPClient(srv.URL, zap.NewNop()).CheckPeriodOpen(context.Background(), "t1", "le1", "2026-10")
			if c.want == nil {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
		})
	}
	// an unregistered period is refused exactly as a locked one is
	if !errors.Is(domain.ErrPeriodNotRegistered, domain.ErrPeriodLocked) || domain.ErrPeriodNotRegistered.Error() == domain.ErrPeriodLocked.Error() {
		t.Fatal("ErrPeriodNotRegistered matches ErrPeriodLocked with its own message")
	}
}
