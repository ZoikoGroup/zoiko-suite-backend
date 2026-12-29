//go:build integration

package store_test

// D5 handoff contract: the banking event as it is really written to the outbox must have exactly the shape of the checked-in example
// that accounts-receivable-svc's consumer test loads (contracts/events/examples). If either side changes the wire shape this fails
// here, or in AR's test, instead of in production. Set DUMP_EVENT_EXAMPLES=<dir> to write the real payloads there when updating the examples (then normalize the ids by hand).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"zoiko.io/banking-connector-svc/internal/domain"
)

var rfc3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`)

// shapeOf reduces a decoded JSON value to its structure: object keys (sorted), and for scalars only the kind of value.
func shapeOf(v any) string {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%q:%s", k, shapeOf(t[k])))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		if len(t) == 0 {
			return "[]"
		}
		return "[" + shapeOf(t[0]) + "]"
	case string:
		if rfc3339.MatchString(t) {
			return "time"
		}
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case nil:
		return "null"
	}
	return "?"
}

func decodeJSON(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, b)
	}
	return v
}

func TestInboundSettlement_EmittedEventsMatchTheContractExamples(t *testing.T) {
	f := newSettleFx(t, "tenant-d5-contract")
	valueDate := "2026-11-30" // the example carries bank_value_date (TR-05c1)
	txn := f.creditDated("250.50", "INV-77", true, &valueDate)
	s, _, err := f.confirm(txn, domain.ClassCustomerReceipt, "INV-77")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.ReverseInboundSettlement(f.ctx, domain.ReverseInboundSettlementParams{TenantID: f.tenant, SettlementID: s.SettlementID,
		Reason: "returned by the payer's bank", EvidenceReference: "bank-return-77", ActorPrincipalID: "treasury-2", CorrelationID: "corr-2"}); err != nil {
		t.Fatal(err)
	}
	for suffix, file := range map[string]string{"inbound-settlement.confirmed": "inbound-settlement.confirmed.example.json", "inbound-settlement.reversed": "inbound-settlement.reversed.example.json"} {
		var payload string
		if err := f.admin.QueryRow(f.ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%'||$3
			ORDER BY created_at DESC LIMIT 1`, f.tenant, s.SettlementID, suffix).Scan(&payload); err != nil {
			t.Fatalf("%s: %v", suffix, err)
		}
		if dir := os.Getenv("DUMP_EVENT_EXAMPLES"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(payload), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		example, err := os.ReadFile(filepath.Join("..", "..", "contracts", "events", "examples", file))
		if err != nil {
			t.Fatalf("%s: the contract example is missing: %v", file, err)
		}
		if got, want := shapeOf(decodeJSON(t, []byte(payload))), shapeOf(decodeJSON(t, example)); got != want {
			t.Fatalf("%s: the emitted event no longer has the shape of the checked-in example, which the AR consumer test loads.\nemitted: %s\nexample: %s\nUpdate the example (DUMP_EVENT_EXAMPLES=1) and run accounts-receivable-svc's tests.", suffix, got, want)
		}
	}
}
