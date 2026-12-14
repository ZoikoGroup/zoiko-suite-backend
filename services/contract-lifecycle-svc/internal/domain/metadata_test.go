package domain

import (
	"strings"
	"testing"
)

func TestNormalizeJurisdiction(t *testing.T) {
	for in, want := range map[string]string{"": "", " gb ": "GB", "us-de": "US-DE", "EU_27": "EU_27"} {
		got, err := NormalizeJurisdiction(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"G", "-GB", "GB DE", "GB;DROP", strings.Repeat("A", 17)} {
		if _, err := NormalizeJurisdiction(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestValidateRenewalNotice(t *testing.T) {
	ok := func(n int) *int { return &n }
	if ValidateRenewalNotice(nil) != nil || ValidateRenewalNotice(ok(0)) != nil || ValidateRenewalNotice(ok(730)) != nil {
		t.Error("0, 730 and nil must be accepted")
	}
	if ValidateRenewalNotice(ok(-1)) == nil || ValidateRenewalNotice(ok(731)) == nil {
		t.Error("-1 and 731 must be rejected")
	}
}

func TestNormalizeDocumentHash(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for _, in := range []string{h, strings.ToUpper(h), "sha256:" + h, "  " + h + " "} {
		got, err := NormalizeDocumentHash(in)
		if err != nil || got != h {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	if got, err := NormalizeDocumentHash(""); err != nil || got != "" {
		t.Error("empty must stay empty")
	}
	for _, bad := range []string{"abc", strings.Repeat("g", 64), h + "00"} {
		if _, err := NormalizeDocumentHash(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}
