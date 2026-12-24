package callbackauth

import (
	"strings"
	"testing"
)

// The canonical string is the wire contract with the registry: pin its exact form.
func TestCanonical_ExactForm(t *testing.T) {
	got := Canonical("post", "/v1/x", "t1", "aud", "1700000000", "n-0123456789abcdef", "k1", []byte("body"))
	want := strings.Join([]string{"zoiko-registry-callback-v1", "POST", "/v1/x", "t1", "aud", "1700000000", "n-0123456789abcdef", "k1",
		"230d8358dc8e8890b4c58deeb62912ee2f20357ae92a5cc861b98e68fe31acb5"}, "\n")
	if got != want {
		t.Fatalf("canonical string changed:\n%q\n%q", got, want)
	}
	if Sign([]byte("0123456789abcdef0123456789abcdef"), got) == Sign([]byte("0123456789abcdef0123456789abcdeg"), got) {
		t.Fatal("different secrets signed the same")
	}
}
