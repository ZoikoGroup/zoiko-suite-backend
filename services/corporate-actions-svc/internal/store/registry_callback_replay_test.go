package store_test

import (
	"context"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
)

// T39: a replayed callback (same callback_id) with a fresh nonce and a different payload keeps the FIRST outcome.
// The signature layer stops nonce reuse; this proves the record layer holds the first answer when a registry
// (or an attacker holding a valid key) later sends the same callback_id with another outcome.
func TestRegistryCallback_ReplayWithDifferentPayloadKeepsFirstOutcome(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	sub := domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, SubmittedOn: "2026-01-20", RegistryRef: "REG-1"}
	first, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "filer", sub)
	if err != nil {
		t.Fatal(err)
	}
	cb := domain.RegistryCallback{CallbackID: "cb-t39", FilingID: first.FilingID, SubjectID: issue.TxnID, RegistryRef: "REG-1",
		TransportStatus: domain.TransportStatusReported, ReportedOutcome: "ACCEPTED", OccurredAt: "2026-01-21T09:00:00Z"}
	ev1, dup, err := f.s.RecordRegistryCallback(f.ctx, cb, "wl-registry", evDigest, "corr-1")
	if err != nil || dup {
		t.Fatalf("first: dup=%v %v", dup, err)
	}
	replay := cb
	replay.ReportedOutcome, replay.OccurredAt = "REJECTED", "2026-01-22T09:00:00Z"
	ev2, dup, err := f.s.RecordRegistryCallback(f.ctx, replay, "wl-registry", "ff"+evDigest[2:], "corr-2")
	if err != nil || !dup {
		t.Fatalf("replay must be reported as a duplicate: dup=%v %v", dup, err)
	}
	if ev2.TransportEventID != ev1.TransportEventID || ev2.ReportedOutcome != "ACCEPTED" {
		t.Fatalf("the first outcome must be returned: %+v", ev2)
	}
	var n int
	var outcome string
	_ = pool.QueryRow(context.Background(), `SELECT count(*), max(reported_outcome) FROM share_filing_transport_events WHERE callback_id = 'cb-t39'`).Scan(&n, &outcome)
	if n != 1 || outcome != "ACCEPTED" {
		t.Fatalf("one row, first outcome: n=%d outcome=%s", n, outcome)
	}
}
