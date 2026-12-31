package events

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestSweepCorrelation_OneRunOneId_RunsDiffer_HumanContextHasNone(t *testing.T) {
	if SweepCorrelationFrom(context.Background()) != "" {
		t.Fatal("a context outside a sweep run must carry no correlation id")
	}
	run1 := WithSweepRun(context.Background())
	run2 := WithSweepRun(context.Background())
	a, b := SweepCorrelationFrom(run1), SweepCorrelationFrom(run2)
	if !strings.HasPrefix(a, SweepCorrelationPrefix) || len(a) <= len(SweepCorrelationPrefix) {
		t.Fatalf("id %q is not marked system-originated", a)
	}
	if a == b {
		t.Fatalf("two runs share an id: %s", a)
	}
	if again := SweepCorrelationFrom(WithSweepRun(run1)); again != a {
		t.Fatalf("a nested step changed the run id: %s -> %s", a, again)
	}
}

func TestSweepCorrelation_StrictNoLongerParksForMissingCorrelationOrCausation(t *testing.T) {
	defer SetStrictPayload(false)
	SetStrictPayload(true)
	id := SweepCorrelationFrom(WithSweepRun(context.Background()))
	without := rendered(t, NewEvent("e1", PublishParams{EventType: "containment.switch.review_overdue", ContractID: "s1", TenantID: "t1", LegalEntityID: "le1", ActorID: "system:containment-review-sweep"}))
	with := rendered(t, NewEvent("e2", PublishParams{EventType: "containment.switch.review_overdue", ContractID: "s1", TenantID: "t1", LegalEntityID: "le1", ActorID: "system:containment-review-sweep", CorrelationID: id}))
	errWithout := checkPublication(nil, "o1", without)
	if errWithout == nil || !strings.Contains(errWithout.Error(), "correlationid") {
		t.Fatalf("expected the id-less event to be parked for correlation, got %v", errWithout)
	}
	if err := checkPublication(nil, "o2", with); err != nil && (strings.Contains(err.Error(), "correlationid") || strings.Contains(err.Error(), "causationid")) {
		t.Fatalf("sweep event with a run id still parked for correlation/causation: %v", err)
	}
	var m map[string]any
	if jsonErr := jsonUnmarshal(with, &m); jsonErr != nil || m["correlationid"] != id || m["causationid"] != id {
		t.Fatalf("correlationid/causationid = %v / %v, want %s", m["correlationid"], m["causationid"], id)
	}
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
