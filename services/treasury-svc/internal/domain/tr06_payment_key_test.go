package domain_test

import (
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

// Tracker TR-06: payment keys round-trip, generation 1 keeps the transfer
// id (attempts made before TR-06 stay addressable), and nothing else parses.
func TestTR06_PaymentKeys(t *testing.T) {
	for gen, want := range map[int]string{0: "tr-1", 1: "tr-1", 2: "tr-1:2", 10: "tr-1:10"} {
		if got := domain.TransferPaymentKey("tr-1", gen); got != want {
			t.Fatalf("generation %d: %q, want %q", gen, got, want)
		}
		if got := domain.TransferSourceReference("tr-1", gen); got != "treasury-transfer:"+want {
			t.Fatalf("generation %d: source reference %q", gen, got)
		}
		id, g, ok := domain.ParseTransferSourceReference("treasury-transfer:" + want)
		if !ok || id != "tr-1" || g != max(1, gen) {
			t.Fatalf("%q reads back as %q %d %v", want, id, g, ok)
		}
	}
	for _, bad := range []string{"", ":2", "tr-1:", "tr-1:1", "tr-1:0", "tr-1:-2", "tr-1:02", "tr-1:+2", "tr-1:2x", "tr-1:2:3", "tr-1: 2"} {
		if id, g, ok := domain.ParseTransferPaymentKey(bad); ok {
			t.Fatalf("%q parsed as %q %d", bad, id, g)
		}
	}
	for _, other := range []string{"ap-payment:tr-1", "Treasury-Transfer:tr-1", "x-treasury-transfer:tr-1", "treasury-transfer"} {
		if _, _, ok := domain.ParseTransferSourceReference(other); ok {
			t.Fatalf("%q read as a treasury transfer's", other)
		}
	}
}
