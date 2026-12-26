package handler

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func splitCases() []struct {
	path, legacy, split string
	body                any
} {
	return []struct {
		path, legacy, split string
		body                any
	}{
		{"/deadline-override", "OBLIGATION_DISPUTE_RESOLVE", "OBLIGATION_DISPUTE_DEADLINE_OVERRIDE", overrideBody()},
		{"/reconcile", "OBLIGATION_DISPUTE_REVIEW", "OBLIGATION_DISPUTE_RECONCILE", reconcileBody()},
	}
}

func TestSplitActions_FlagFalse_LegacyOnly(t *testing.T) {
	for _, tc := range splitCases() {
		// legacy holder passes and exactly the legacy action was asked
		g := &grantAuthz{grants: map[string]bool{"p1|le-1|" + tc.legacy: true}}
		h, _ := newQ3Handler(g)
		if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1"+tc.path, tc.body); w.Code != http.StatusOK {
			t.Fatalf("%s legacy holder, flag off: %d", tc.path, w.Code)
		}
		if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+tc.legacy {
			t.Fatalf("%s asked %v", tc.path, g.asked)
		}
		// holder of only the new action is refused
		h, c := newQ3Handler(&grantAuthz{grants: map[string]bool{"p1|le-1|" + tc.split: true}})
		if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1"+tc.path, tc.body); w.Code != http.StatusForbidden {
			t.Fatalf("%s split-only holder, flag off: %d, want 403", tc.path, w.Code)
		}
		if c.overrides != 0 || c.reconciles != 0 {
			t.Fatal("refused command reached the store")
		}
	}
}

func TestSplitActions_FlagTrue_SplitInsteadOfLegacy(t *testing.T) {
	for _, tc := range splitCases() {
		g := &grantAuthz{grants: map[string]bool{"p1|le-1|" + tc.split: true}}
		h, _ := newQ3Handler(g)
		h.WithSplitActions(true)
		if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1"+tc.path, tc.body); w.Code != http.StatusOK {
			t.Fatalf("%s split holder, flag on: %d", tc.path, w.Code)
		}
		if len(g.asked) != 1 || g.asked[0] != "p1|le-1|"+tc.split {
			t.Fatalf("%s asked %v (must be only the split action)", tc.path, g.asked)
		}
		// broad-action-only holder is refused: no OR fallback
		h, c := newQ3Handler(&grantAuthz{grants: map[string]bool{"p1|le-1|" + tc.legacy: true}})
		h.WithSplitActions(true)
		if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1"+tc.path, tc.body); w.Code != http.StatusForbidden {
			t.Fatalf("%s broad-only holder, flag on: %d, want 403", tc.path, w.Code)
		}
		if c.overrides != 0 || c.reconciles != 0 {
			t.Fatal("refused command reached the store")
		}
	}
}

func TestSplitActions_TableMatchesOpenAPI(t *testing.T) {
	raw, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for route, e := range splitActionTable {
		f := strings.SplitN(route, " ", 2)
		op, _ := spec.Paths[f[1]][strings.ToLower(f[0])].(map[string]any)
		if op["x-required-action"] != e.Legacy || op["x-required-action-split"] != e.Split {
			t.Fatalf("%s: spec has %v / %v, table has %s / %s", route, op["x-required-action"], op["x-required-action-split"], e.Legacy, e.Split)
		}
	}
}
