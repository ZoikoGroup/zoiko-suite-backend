package handler_test

// ZS-LEG-DEC-083 E5: LEGAL_SPLIT_ACTIONS_ENFORCED. Flag off (the default) enforces OBLIGATION_CLOCK_CREATE for the licence
// deadline evaluation exactly as before; on, LICENCE_DEADLINE_EVALUATE is enforced INSTEAD. There is no OR-fallback.

import (
	"bufio"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/handler"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
)

func splitRig(t *testing.T, g *q3Authz, enforced *bool) *dlRig {
	t.Helper()
	rig := newDeadlineRig(t)
	now := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{}, &stubValidator{}, g, zap.NewNop())
	if enforced != nil {
		h.WithSplitActions(*enforced)
	}
	h.WithLicenceDeadlines(rig.mem, rig.permits, rig.rules, rig.rules, func() time.Time { return now })
	handler.RegisterRoutes(r, h)
	rig.router = r
	return rig
}

func bp(b bool) *bool { return &b }

func TestSplit_DefaultPreservesLegacyAction(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_CLOCK_CREATE": true}}
	rig := splitRig(t, g, nil) // flag never set: zero value
	if code, _, body := rig.post(t, "sp-def", dlBody("")); code != http.StatusCreated {
		t.Fatalf("default evaluate with the legacy action: %d %s", code, body)
	}
	if len(g.asked) != 1 || g.asked[0] != licEntity+"|OBLIGATION_CLOCK_CREATE" {
		t.Fatalf("asked %v", g.asked)
	}
}

func TestSplit_FlagOff_NewActionAloneIsRefused(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|LICENCE_DEADLINE_EVALUATE": true}}
	rig := splitRig(t, g, bp(false))
	if code, _, body := rig.post(t, "sp-off", dlBody("")); code != http.StatusForbidden {
		t.Fatalf("flag off, new action only: %d %s", code, body)
	}
	if len(g.asked) != 1 || g.asked[0] != licEntity+"|OBLIGATION_CLOCK_CREATE" || rig.mem.recs != 0 {
		t.Fatalf("asked %v recs %d", g.asked, rig.mem.recs)
	}
}

func TestSplit_FlagOn_BroadActionAloneIsRefused_NewActionAllows(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_CLOCK_CREATE": true}}
	rig := splitRig(t, g, bp(true))
	if code, _, body := rig.post(t, "sp-on-1", dlBody("")); code != http.StatusForbidden {
		t.Fatalf("flag on, broad action only: %d %s", code, body)
	}
	if rig.mem.recs != 0 || len(rig.rules.calls) != 0 {
		t.Fatal("a refused evaluation recorded a row or consulted the rule pack")
	}
	if len(g.asked) != 1 || g.asked[0] != licEntity+"|LICENCE_DEADLINE_EVALUATE" {
		t.Fatalf("flag on must ask the new action only (no OR, no both): %v", g.asked)
	}
	g = &q3Authz{grants: map[string]bool{licEntity + "|LICENCE_DEADLINE_EVALUATE": true}}
	rig = splitRig(t, g, bp(true))
	if code, _, body := rig.post(t, "sp-on-2", dlBody("")); code != http.StatusCreated {
		t.Fatalf("flag on, new action: %d %s", code, body)
	}
}

func TestSplit_FlagOn_PreviewAndReadsKeepOBLIGATION_READ(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_READ": true}}
	rig := splitRig(t, g, bp(true))
	if w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil); w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
}

func TestSplit_TableMatchesRouterAndOpenAPI(t *testing.T) {
	f, err := os.Open("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pathRe := regexp.MustCompile(`^  (/\S+):\s*$`)
	opRe := regexp.MustCompile(`^    (get|post|put|patch|delete):`)
	reqRe := regexp.MustCompile(`^      x-required-action:\s*(\S+)`)
	splitRe := regexp.MustCompile(`^      x-split-required-action:\s*(\S+)`)
	legacy, split := map[string]string{}, map[string]string{}
	path, op := "", ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := pathRe.FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if m := opRe.FindStringSubmatch(line); m != nil {
			op = strings.ToUpper(m[1]) + " " + path
		} else if m := reqRe.FindStringSubmatch(line); m != nil {
			legacy[op] = m[1]
		} else if m := splitRe.FindStringSubmatch(line); m != nil {
			split[op] = m[1]
		}
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, handler.New(&stubStore{}, &stubValidator{}, &stubAuthz{}, zap.NewNop()).WithLicenceDeadlines(nil, nil, nil, nil, nil))
	routed := map[string]bool{}
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routed[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	})
	for _, row := range authz.SplitRoutes {
		k := row.Method + " " + row.Route
		if !routed[k] {
			t.Errorf("%s is in the action table but not routed", k)
		}
		if legacy[k] != row.Legacy {
			t.Errorf("%s: openapi x-required-action %q, table legacy %q", k, legacy[k], row.Legacy)
		}
		if split[k] != row.Split {
			t.Errorf("%s: openapi x-split-required-action %q, table split %q", k, split[k], row.Split)
		}
	}
	for k := range routed {
		if strings.Contains(k, "/v1/licence-deadline-evaluations") {
			if _, err := authz.ActionFor(strings.SplitN(k, " ", 2)[0], strings.SplitN(k, " ", 2)[1], false); err != nil {
				t.Errorf("routed licence-deadline route without a table row: %s", k)
			}
		}
	}
}
