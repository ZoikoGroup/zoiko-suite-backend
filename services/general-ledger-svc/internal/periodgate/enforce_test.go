package periodgate_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/periodgate"
)

func stateBody(state string, allowed bool, reason string) string {
	return fmt.Sprintf(`{"period_id":"p","period_key":"FY2026-P07","state":%q,"posting_allowed":%v,"posting_mode":"X","reason":%q,"version":1,"state_version":1}`,
		state, allowed, reason)
}

var datedRef = close.PeriodRef{LegalEntityID: "le-1", PeriodName: "2026-07", PostingDate: domain.Date{Time: time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC)}, JournalID: "j-1"}

func newEnforcer(t *testing.T, inner close.Client, gateURL string) (*periodgate.Enforcer, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	e := periodgate.NewEnforcer(inner, periodgate.NewClient(gateURL, time.Second), periodgate.NewMetrics(reg), reg, zap.NewNop(), time.Second)
	return e, reg
}

// The decision table: REF-05's answer x the legacy answer -> what GL acts on.
func TestEnforce_DecisionTable(t *testing.T) {
	hard := fmt.Errorf("%w", domain.ErrPeriodHardClosed)
	cases := []struct {
		name   string
		gate   http.HandlerFunc
		legacy error
		want   error // nil = posts
	}{
		{"both open", respond(200, stateBody("OPEN", true, "PERIOD_OPEN")), nil, nil},
		{"reopen in window, legacy reopened", respond(200, stateBody("REOPEN_AUTHORIZED", true, "REOPEN_AUTHORIZED_IN_SCOPE_AND_WINDOW")), nil, nil},
		// REF-05 authoritative block, even if ACC-14 (e.g. an unregistered close period) says open.
		{"REF-05 hard closed, legacy open", respond(200, stateBody("HARD_CLOSED", false, "PERIOD_HARD_CLOSED")), nil, domain.ErrPeriodHardClosed},
		{"REF-05 reclosed", respond(200, stateBody("RECLOSED", false, "PERIOD_RECLOSED")), nil, domain.ErrPeriodHardClosed},
		{"REF-05 reopen expired", respond(200, stateBody("REOPEN_AUTHORIZED", false, "REOPEN_WINDOW_EXPIRED")), nil, domain.ErrPeriodHardClosed},
		// REF-05's SOFT_CLOSED is "only with the soft-close exception": GL's authorized override.
		{"REF-05 soft closed, legacy open", respond(200, stateBody("SOFT_CLOSED", false, "SOFT_CLOSED_RESTRICTED")), nil, domain.ErrSoftCloseOverrideRequired},
		{"both soft closed", respond(200, stateBody("SOFT_CLOSED", false, "SOFT_CLOSED_RESTRICTED")), domain.ErrSoftCloseOverrideRequired, domain.ErrSoftCloseOverrideRequired},
		// CLOSE_REVIEW is finer than REF-05's SOFT_CLOSED: ACC-14's close-journals-only rule is kept.
		{"close review", respond(200, stateBody("SOFT_CLOSED", false, "SOFT_CLOSED_RESTRICTED")), domain.ErrCloseJournalsOnly, domain.ErrCloseJournalsOnly},
		// ACC-14 still refuses on its own: the stricter answer wins either way.
		{"REF-05 open, legacy hard closed", respond(200, stateBody("OPEN", true, "PERIOD_OPEN")), hard, domain.ErrPeriodHardClosed},
		{"REF-05 open, legacy unavailable", respond(200, stateBody("OPEN", true, "PERIOD_OPEN")), domain.ErrCloseServiceUnavailable, domain.ErrCloseServiceUnavailable},
		// Unregistered, ambiguous and unanswered dates are refused; never a default open.
		{"not registered", respond(404, `{"code":"PERIOD_NOT_FOUND"}`), nil, domain.ErrPeriodNotRegistered},
		{"ambiguous", respond(409, `{"code":"RULE_AMBIGUOUS"}`), nil, domain.ErrPeriodAmbiguous},
		{"REF-05 5xx", respond(503, `{"code":"DEPENDENCY_UNAVAILABLE"}`), nil, domain.ErrPeriodAuthorityUnavailable},
		{"REF-05 bad body", respond(200, `{"state":"OPEN"}`), nil, domain.ErrPeriodAuthorityUnavailable},
		{"REF-05 401", respond(401, `{"code":"UNAUTHENTICATED"}`), nil, domain.ErrPeriodAuthorityUnavailable},
		// A definitive refusal is reported over "could not confirm", so callers do not retry it.
		{"REF-05 closed, legacy unavailable", respond(200, stateBody("HARD_CLOSED", false, "PERIOD_HARD_CLOSED")), domain.ErrCloseServiceUnavailable, domain.ErrPeriodHardClosed},
		{"not registered beats soft close", respond(404, `{"code":"PERIOD_NOT_FOUND"}`), domain.ErrSoftCloseOverrideRequired, domain.ErrPeriodNotRegistered},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGate(t, c.gate)
			e, _ := newEnforcer(t, &fakeClose{err: c.legacy}, g.URL)
			err := e.CheckPeriodOpenAt(context.Background(), "t-1", datedRef)
			if c.want == nil {
				if err != nil {
					t.Fatalf("want posting allowed, got %v", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
		})
	}
}

func TestEnforce_AsksForTheDateToPost(t *testing.T) {
	g := newGate(t, respond(200, stateBody("OPEN", true, "PERIOD_OPEN")))
	e, _ := newEnforcer(t, &fakeClose{}, g.URL)
	_ = e.CheckPeriodOpenAt(context.Background(), "t-1", datedRef)
	r := g.last.Load().(*http.Request)
	q := r.URL.Query()
	if q.Get("legal_entity_id") != "le-1" || q.Get("date") != "2026-07-15" || q.Get("purpose") != "post" || r.Header.Get("X-Tenant-Id") != "t-1" {
		t.Fatalf("resolve request %v tenant %q", q, r.Header.Get("X-Tenant-Id"))
	}
}

// Without a date REF-05 cannot be asked, so the check refuses instead of falling back to the legacy answer.
func TestEnforce_UndatedCheckRefused(t *testing.T) {
	g := newGate(t, respond(200, stateBody("OPEN", true, "PERIOD_OPEN")))
	legacy := &fakeClose{}
	e, _ := newEnforcer(t, legacy, g.URL)
	if err := e.CheckPeriodOpen(context.Background(), "t-1", "le-1", "2026-07"); !errors.Is(err, domain.ErrPostingDateRequired) {
		t.Fatalf("undated: %v", err)
	}
	if err := e.CheckPeriodOpenAt(context.Background(), "t-1", close.PeriodRef{LegalEntityID: "le-1", PeriodName: "2026-07"}); !errors.Is(err, domain.ErrPostingDateRequired) {
		t.Fatalf("zero date: %v", err)
	}
	if g.hits.Load() != 0 || legacy.calls.Load() != 0 {
		t.Fatal("an undated check must not consult either side")
	}
}

func TestEnforce_UnreachableAndSlowGateRefuse(t *testing.T) {
	g := newGate(t, respond(200, stateBody("OPEN", true, "PERIOD_OPEN")))
	url := g.URL
	g.Close()
	e, _ := newEnforcer(t, &fakeClose{}, url)
	if err := e.CheckPeriodOpenAt(context.Background(), "t-1", datedRef); !errors.Is(err, domain.ErrPeriodAuthorityUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}

	slow := newGate(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
		respond(200, stateBody("OPEN", true, "PERIOD_OPEN"))(w, r)
	})
	reg := prometheus.NewRegistry()
	e2 := periodgate.NewEnforcer(&fakeClose{}, periodgate.NewClient(slow.URL, 5*time.Second), periodgate.NewMetrics(reg), reg, zap.NewNop(), 150*time.Millisecond)
	start := time.Now()
	err := e2.CheckPeriodOpenAt(context.Background(), "t-1", datedRef)
	if !errors.Is(err, domain.ErrPeriodAuthorityUnavailable) {
		t.Fatalf("slow: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the binding call must be bounded by its timeout, took %v", d)
	}
}

// A panicking gate is "could not confirm", never "allowed".
func TestEnforce_PanickingGateRefuses(t *testing.T) {
	reg := prometheus.NewRegistry()
	e := periodgate.NewEnforcer(&fakeClose{}, panicGate{}, periodgate.NewMetrics(reg), reg, zap.NewNop(), time.Second)
	if err := e.CheckPeriodOpenAt(context.Background(), "t-1", datedRef); !errors.Is(err, domain.ErrPeriodAuthorityUnavailable) {
		t.Fatalf("panic: %v", err)
	}
}

func TestEnforce_MetricsRecordWhoDecided(t *testing.T) {
	g := newGate(t, respond(200, stateBody("HARD_CLOSED", false, "PERIOD_HARD_CLOSED")))
	e, reg := newEnforcer(t, &fakeClose{}, g.URL)
	_ = e.CheckPeriodOpenAt(context.Background(), "t-1", datedRef)
	if v := counter(t, reg, "gl_period_gate_enforced_total", map[string]string{"outcome": "refused", "by": "gate"}); v != 1 {
		t.Errorf("enforced{refused,gate} = %v", v)
	}
	// The shadow comparison keeps running, so drift stays visible after the switch.
	if v := counter(t, reg, "gl_period_gate_comparisons_total", map[string]string{"legacy": "allowed", "gate": "blocked", "agree": "false"}); v != 1 {
		t.Errorf("comparison{allowed,blocked,false} = %v", v)
	}
}

func TestWrap_Modes(t *testing.T) {
	inner := &fakeClose{}
	if got := periodgate.Wrap(periodgate.Settings{Mode: "off"}, inner, prometheus.NewRegistry(), zap.NewNop()); got != close.Client(inner) {
		t.Error("off must return the legacy client itself")
	}
	if _, ok := periodgate.Wrap(periodgate.Settings{Mode: "shadow", Timeout: time.Second}, inner, prometheus.NewRegistry(), zap.NewNop()).(*periodgate.Shadow); !ok {
		t.Error("shadow must wrap in a Shadow")
	}
	if _, ok := periodgate.Wrap(periodgate.Settings{Mode: "enforce"}, inner, prometheus.NewRegistry(), zap.NewNop()).(*periodgate.Enforcer); !ok {
		t.Error("enforce must wrap in an Enforcer")
	}
}
