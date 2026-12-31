package feed

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"zoiko.io/obligations-svc/internal/domain"
)

// testdata/legal_events holds exact envelopes as the eight legal services put them on the wire today: the legacy
// members (event_id, event_type, payload, ...) with the ZS-EVENT-001 attributes (specversion, id, type, subject,
// tenantid, data, ...) beside them. The register feed reads only legacy members, so they must be enough.
func legalSample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "legal_events", name))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m["specversion"] != "1.0" {
		t.Fatalf("%s is not a canonical-beside-legacy sample: %v", name, err)
	}
	if m["id"] != m["event_id"] {
		t.Fatalf("%s: canonical id %v differs from legacy event_id %v; consumers de-duplicating on either would disagree", name, m["id"], m["event_id"])
	}
	return b
}

func sampleRule(id, svc, eventType, anchor string) *domain.FeedRule {
	return &domain.FeedRule{RuleID: id, TenantID: "tenant-1", SourceService: svc, EventType: eventType, JurisdictionCode: "*",
		AnchorPath: anchor, AnchorKind: domain.FeedAnchorEventDate, RuleObligationCode: "X", ObligationDefinitionID: "d-1", ClockClass: "REGULATORY"}
}

func TestRegisterEventsWithCanonicalAttributesStartClocksOnce(t *testing.T) {
	cases := []struct {
		file, svc, eventType, anchor, wantID, wantObjType, wantObj, wantJuris, wantDate string
	}{
		{"filing-tracker-permit.json", "filing-tracker-svc", "permit.issued", "payload.permit.issued_date",
			"55555555-2222-7333-8444-555555555555", "permit", "ffffffff-0000-4000-8000-000000000001", "GB", "2026-12-01"},
		{"contract-lifecycle-ip.json", "contract-lifecycle-svc", "ip.registered", "payload.registration_date",
			"33333333-2222-7333-8444-555555555555", "ip_asset", "dddddddd-0000-4000-8000-000000000001", "GB", "2026-12-01"},
		{"corporate-actions-office.json", "corporate-actions-svc", "office_appointment.recorded", "payload.appointment.effective_date",
			"66666666-2222-7333-8444-555555555555", "office_appointment", "99999999-0000-4000-8000-000000000001", "GB", "2026-12-01"},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			raw := legalSample(t, c.file)
			st := &fakeStore{rules: []*domain.FeedRule{sampleRule("r-1", c.svc, c.eventType, c.anchor)}}
			ev := &fakeEval{answer: started}
			in := newIntake(st, ev)
			for i := 0; i < 2; i++ { // a redelivery
				if _, err := in.Handle(context.Background(), raw); err != nil {
					t.Fatal(err)
				}
			}
			if len(st.rows) != 1 || st.rows[0].Outcome != domain.FeedClockStarted || st.rows[0].SourceEventID != c.wantID ||
				st.rows[0].AnchorDate != c.wantDate || st.rows[0].SourceService != c.svc {
				t.Fatalf("rows: %+v", st.rows)
			}
			got := ev.calls[0]
			if got.IdempotencyKey != "rf-"+c.wantID+"-r-1" || got.SourceObjectType != c.wantObjType || got.SourceObjectID != c.wantObj ||
				got.JurisdictionCode != c.wantJuris || got.TenantID != "tenant-1" || got.LegalEntityID != "le-1" || got.CorrelationID != "corr-1" {
				t.Fatalf("evaluation: %+v", got)
			}
			if ev.calls[0].IdempotencyKey != ev.calls[1].IdempotencyKey {
				t.Fatal("a redelivery must reuse the idempotency key")
			}
			// the stored event keeps every member, canonical ones included, for re-evaluation
			var stored map[string]any
			if err := json.Unmarshal(st.rows[0].Event, &stored); err != nil || stored["type"] == nil || stored["event_type"] != c.eventType {
				t.Fatalf("stored event: %v %v", stored, err)
			}
			if _, ok := parseEvent(st.rows[0].Event); !ok {
				t.Fatal("a stored canonical-beside-legacy event must parse again on re-evaluation")
			}
		})
	}
}

// A rule written against the canonical data member reads the same value as one written against payload.
func TestAnchorMayBeReadFromTheCanonicalDataMember(t *testing.T) {
	raw := legalSample(t, "filing-tracker-permit.json")
	st := &fakeStore{rules: []*domain.FeedRule{sampleRule("r-1", "filing-tracker-svc", "permit.issued", "data.permit.issued_date")}}
	if _, err := newIntake(st, &fakeEval{answer: started}).Handle(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if len(st.rows) != 1 || st.rows[0].AnchorDate != "2026-12-01" {
		t.Fatalf("rows: %+v", st.rows)
	}
}

// Every other legal event on the same topics (contracts, matters, filings, clauses, e-signature, resolutions,
// obligations) is not a register date: it must be ignored cleanly, never error (an error would be retried forever)
// and never leave a row.
func TestNonRegisterLegalEventsAreIgnoredNotRetried(t *testing.T) {
	for _, f := range []string{"contract-lifecycle-contract.json", "contract-lifecycle-matter.json", "corporate-actions.json", "filing-tracker.json",
		"board-resolutions.json", "clause-template.json", "obligation-tracking.json", "esignature.json", "obligations.json"} {
		t.Run(f, func(t *testing.T) {
			st := &fakeStore{}
			res, err := newIntake(st, &fakeEval{answer: started}).Handle(context.Background(), legalSample(t, f))
			if err != nil || !res.Ignored || len(st.rows) != 0 {
				t.Fatalf("res=%+v err=%v rows=%d", res, err, len(st.rows))
			}
		})
	}
}
