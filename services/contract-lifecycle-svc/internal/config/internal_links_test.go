package config

import "testing"

func TestPlaintextLinkRefusedOutsideLocal(t *testing.T) {
	link := Link{Env: "ESIGNATURE_SERVICE_URL", URL: "http://esignature-integration-svc:8148"}
	if err := CheckInternalLinks(false, false, link); err == nil {
		t.Fatal("plain HTTP outside a developer environment must be refused")
	}
}

func TestPlaintextLinkAllowedLocallyAndByExplicitOverride(t *testing.T) {
	link := Link{Env: "ESIGNATURE_SERVICE_URL", URL: "http://esignature-integration-svc:8148"}
	if err := CheckInternalLinks(true, false, link); err != nil {
		t.Fatalf("local: %v", err)
	}
	if err := CheckInternalLinks(false, true, link); err != nil {
		t.Fatalf("override: %v", err)
	}
}

func TestHTTPSAndUnsetLinksPass(t *testing.T) {
	if err := CheckInternalLinks(false, false, Link{Env: "A", URL: "https://esignature-integration-svc:8452"}, Link{Env: "B", URL: ""}); err != nil {
		t.Fatalf("https and unset must pass: %v", err)
	}
}

func TestRefusalNamesTheVariableAndTheOverride(t *testing.T) {
	err := CheckInternalLinks(false, false, Link{Env: "ESIGNATURE_SERVICE_URL", URL: "HTTP://x:1"})
	if err == nil {
		t.Fatal("scheme match must be case-insensitive")
	}
	for _, want := range []string{"ESIGNATURE_SERVICE_URL", AllowPlaintextEnv} {
		if !contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %s", err, want)
		}
	}
}

func TestOverrideIsExactlyTrue(t *testing.T) {
	get := func(v string) func(string) string { return func(string) string { return v } }
	if PlaintextAllowed(get("yes")) || PlaintextAllowed(get("1")) || !PlaintextAllowed(get("true")) {
		t.Fatal("only the exact value true is an override")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
