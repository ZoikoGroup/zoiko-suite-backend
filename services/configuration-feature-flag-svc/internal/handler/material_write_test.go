package handler

import (
	"net/http/httptest"
	"testing"
)

func TestIsMaterialWrite_ReadsCarryingABodyAreNotWrites(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{"POST", "/v1/config/resolve", false},
		{"POST", "/v1/flags/payroll.new_ui/evaluate", false},
		{"GET", "/v1/flags", false},
		{"HEAD", "/v1/config", false},
		{"POST", "/v1/config", true},
		{"POST", "/v1/flags", true},
		{"POST", "/v1/flags/payroll.new_ui/kill-switch", true},
		{"POST", "/v1/config/changes", true},
		{"PUT", "/v1/config/overrides/tenant", true},
		{"POST", "/v1/config/resolve/extra", true},
	}
	for _, c := range cases {
		if got := IsMaterialWrite(httptest.NewRequest(c.method, c.path, nil)); got != c.want {
			t.Errorf("%s %s: IsMaterialWrite = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}
