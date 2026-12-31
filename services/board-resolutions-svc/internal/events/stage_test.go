package events_test

import (
	"context"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/events"
)

func TestUnit_StagedEventsAreResolvedOnceAndMayBeDeclined(t *testing.T) {
	u := &events.Unit{}
	ctx := events.WithUnit(context.Background(), u)
	if events.UnitFrom(ctx) != u || events.UnitFrom(context.Background()) != nil {
		t.Fatal("the unit does not travel on the context")
	}
	keep := &events.Staged{Params: events.PublishParams{EventType: "resolution.created"}}
	decline := &events.Staged{Params: events.PublishParams{EventType: "resolution.proposed"},
		Payload: func(v any) (any, bool) { return v, false }}
	pick := &events.Staged{Params: events.PublishParams{EventType: "resolution.certified"},
		Payload: func(v any) (any, bool) { return v.([]any)[1], true }}
	u.Stage(keep)
	u.Stage(decline)
	u.Stage(pick)
	if len(u.Pending()) != 3 {
		t.Fatalf("pending %d", len(u.Pending()))
	}
	if p, ok := keep.Resolve("res"); !ok || p != "res" {
		t.Fatalf("a nil payload function carries the store result: %v %v", p, ok)
	}
	if _, ok := decline.Resolve("res"); ok {
		t.Fatal("a payload function can decline the event")
	}
	if p, _ := pick.Resolve([]any{"a", "b"}); p != "b" {
		t.Fatalf("payload %v", p)
	}
	u.MarkDone(keep)
	u.MarkDone(decline)
	if got := u.Pending(); len(got) != 1 || got[0] != pick {
		t.Fatal("done events must not be written twice")
	}
}

func TestAggregateType_GroupsEventsByOrderingAggregate(t *testing.T) {
	for in, want := range map[string]string{
		"meeting.created": "board_meeting", "resolution.passed": "board_resolution", "voting_policy.approved": "board_voting_policy",
		"identity_binding.verified": "board_identity_binding", "containment.switch.engaged": "board_containment_switch",
	} {
		if got := events.AggregateType(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestPublishOutbox_WithoutABrokerFailsInsteadOfClaimingDelivery(t *testing.T) {
	p := events.NewKafkaPublisher(nil, "t", nil)
	if err := p.PublishOutbox(context.Background(), "id", "agg", []byte(`{}`)); err == nil {
		t.Fatal("a row must never be marked published when nothing was sent")
	}
}

func TestNewEvent_UsesTheGivenIdSoARedeliveryKeepsIt(t *testing.T) {
	a := events.NewEvent("evt-123", events.PublishParams{EventType: "resolution.passed", EntityID: "r1", TenantID: "t"})
	b := events.NewEvent("evt-123", events.PublishParams{EventType: "resolution.passed", EntityID: "r1", TenantID: "t"})
	if a.EventID != "evt-123" || a.EventID != b.EventID || a.SourceService != "board-resolutions-svc" {
		t.Fatalf("%+v", a)
	}
}
