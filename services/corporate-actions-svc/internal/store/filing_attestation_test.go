package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
)

var ackReceivedAt = time.Date(2026, 1, 24, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)

// attestation is a complete manual acknowledgement of submission filingID (these filings are SHARE_ISSUE).
func attestation(reviewID, filingID, outcome, registryRef string) domain.AcknowledgeShareFilingRequest {
	reason := ""
	if outcome == domain.FilingRejected {
		reason = "form incomplete"
	}
	return domain.AcknowledgeShareFilingRequest{Outcome: outcome, RegistryRef: registryRef, DecidedOn: "2026-01-25", Reason: reason,
		ReviewID: reviewID, SubmissionID: filingID, Scope: domain.ShareFilingIssue, AuthorityReference: "AUTH-1",
		ReceivedAt: ackReceivedAt, DocumentHash: evDigest, SourceArtifactRef: "vault://documents/versions/v9"}
}

// review records the second person's review of the artifact the acknowledgement (see attestation) will state.
func (f *shareFixture) review(t *testing.T, txnID, filingID, reviewer string) *domain.ShareFilingReview {
	t.Helper()
	rv, err := f.s.ReviewShareFiling(f.ctx, domain.ShareFilingSubjectTxn, txnID, filingID, reviewer, domain.ReviewShareFilingRequest{
		SubmissionID: filingID, Scope: domain.ShareFilingIssue, AuthorityReference: "AUTH-1", ReceivedAt: ackReceivedAt,
		DocumentHash: evDigest, SourceArtifactRef: "vault://documents/versions/v9"})
	if err != nil {
		t.Fatalf("review by %s: %v", reviewer, err)
	}
	return rv
}

func TestShareFilingAttestation_IndependenceCorrelationAndTransportEvidence(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10") // proposed by "secretary"
	other := f.run(t, domain.ShareTxnIssue, 100, "", "bob", "2026-01-11")
	sub := domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, SubmittedOn: "2026-01-20", RegistryRef: "REG-1", PreparedBy: "paralegal", ActingFor: "delegator"}
	first, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "filer", sub)
	if err != nil || first.OnBehalfOf != "delegator" || first.PreparedBy != "paralegal" {
		t.Fatalf("submit: %+v %v", first, err)
	}
	rv := f.review(t, issue.TxnID, first.FilingID, "reviewer")

	// Nobody involved at an earlier stage can review or attest, whatever their role: the submitter, the person they
	// acted for, the preparer of the filing, the preparer of the register change, and the reviewer for the attestation.
	for _, who := range []string{"filer", "FILER", "delegator", "paralegal", "secretary"} {
		if _, err := f.s.ReviewShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, who, domain.ReviewShareFilingRequest{
			SubmissionID: first.FilingID, Scope: domain.ShareFilingIssue, AuthorityReference: "A", ReceivedAt: ackReceivedAt, DocumentHash: evDigest,
			SourceArtifactRef: "vault://d"}); !errors.Is(err, domain.ErrAttestationNotIndependent) {
			t.Errorf("review by %s: %v", who, err)
		}
		if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, who,
			attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")); !errors.Is(err, domain.ErrAttestationNotIndependent) {
			t.Errorf("acknowledgement by %s: %v", who, err)
		}
	}
	for _, who := range []string{"reviewer"} {
		if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, who,
			attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")); !errors.Is(err, domain.ErrAttestationNotIndependent) {
			t.Errorf("the reviewer attesting their own review: %v", err)
		}
	}
	// Acting for the submitter (a delegation) does not make an attestor independent either.
	ack := attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")
	ack.ActingFor = "filer"
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk", ack); !errors.Is(err, domain.ErrAttestationNotIndependent) {
		t.Errorf("acting for the submitter: %v", err)
	}

	// Wrong correlation: another submission id, another scope, a missing review, a review of something else.
	bad := attestation(rv.ReviewID, "sfl-other", domain.FilingAccepted, "ACK-1")
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk", bad); !errors.Is(err, domain.ErrFilingCorrelation) {
		t.Errorf("another submission id: %v", err)
	}
	bad = attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")
	bad.Scope = domain.ShareFilingTransfer
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk", bad); !errors.Is(err, domain.ErrFilingCorrelation) {
		t.Errorf("another scope: %v", err)
	}
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk",
		attestation("srv-nope", first.FilingID, domain.FilingAccepted, "ACK-1")); !errors.Is(err, domain.ErrAckReviewRequired) {
		t.Errorf("no such review: %v", err)
	}
	bad = attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")
	bad.DocumentHash = "ff" + bad.DocumentHash[2:]
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk", bad); !errors.Is(err, domain.ErrAckReviewMismatch) {
		t.Errorf("a different document hash from the one reviewed: %v", err)
	}
	// A filing of another change cannot be answered through this one.
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, other.TxnID, first.FilingID, "clerk",
		attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")); !errors.Is(err, domain.ErrShareFilingNotFound) {
		t.Errorf("a submission of another change: %v", err)
	}

	// A registry callback records transport evidence, never an acknowledgement, and its identity cannot attest.
	cb := domain.RegistryCallback{CallbackID: "cb-1", FilingID: first.FilingID, SubjectID: issue.TxnID, RegistryRef: "reg-1",
		TransportStatus: domain.TransportStatusReported, ReportedOutcome: "ACCEPTED", OccurredAt: "2026-01-21T09:00:00Z"}
	ev, dup, err := f.s.RecordRegistryCallback(f.ctx, cb, "wl-registry", evDigest, "corr-1")
	if err != nil || dup || ev.SourceWorkload != "wl-registry" || ev.ReportedOutcome != "ACCEPTED" {
		t.Fatalf("callback: %+v dup=%v %v", ev, dup, err)
	}
	if _, dup, err := f.s.RecordRegistryCallback(f.ctx, cb, "wl-registry", evDigest, "corr-1"); err != nil || !dup {
		t.Fatalf("the same callback again: dup=%v %v", dup, err)
	}
	var transport, acks int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM share_filing_transport_events`).Scan(&transport)
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM share_register_filings WHERE kind <> 'SUBMISSION'`).Scan(&acks)
	if transport != 1 || acks != 0 {
		t.Fatalf("a callback must record one transport row and no acknowledgement: transport=%d acknowledgements=%d", transport, acks)
	}
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "wl-registry",
		attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")); !errors.Is(err, domain.ErrAttestationNotIndependent) {
		t.Errorf("a callback identity used as an attestor: %v", err)
	}
	for name, mut := range map[string]func(*domain.RegistryCallback){
		"another filing": func(c *domain.RegistryCallback) { c.FilingID = "sfl-nope" },
		"another change": func(c *domain.RegistryCallback) { c.SubjectID = other.TxnID },
		"another ref":    func(c *domain.RegistryCallback) { c.CallbackID, c.RegistryRef = "cb-2", "REG-OTHER" },
	} {
		c := cb
		mut(&c)
		if _, _, err := f.s.RecordRegistryCallback(f.ctx, c, "wl-registry", evDigest, ""); err == nil {
			t.Errorf("a callback for %s was accepted", name)
		}
	}
	// The independent attestation works, and the database repeats the rule if the store were bypassed.
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk",
		attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-1")); err != nil {
		t.Fatalf("independent attestation: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type, subject_id,
		filing_type, kind, outcome, registry_ref, occurred_on, answers_filing_id, recorded_by, review_id, reviewed_by, authority_reference, received_at,
		document_hash, source_artifact_ref) VALUES ('raw-1','tenant-a','le-1','SHARE_TRANSACTION','`+issue.TxnID+`','SHARE_ISSUE','ACKNOWLEDGEMENT','ACCEPTED','R',
		'2026-01-25','`+first.FilingID+`','filer','`+rv.ReviewID+`','reviewer','A',now(),'`+evDigest+`','vault://x')`); err == nil {
		t.Error("the database accepted an acknowledgement by the submitter")
	}
	// Transport and review rows are append-only.
	for _, q := range []string{`UPDATE share_filing_transport_events SET callback_id = 'x'`, `DELETE FROM share_filing_transport_events`,
		`UPDATE share_filing_reviews SET reviewed_by = 'x'`, `DELETE FROM share_filing_reviews`} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	if _, err := f.s.ListFilingTransportEvents(tenantCtx("tenant-b"), domain.ShareFilingSubjectTxn, issue.TxnID); err == nil {
		t.Error("another tenant listed the transport evidence")
	}
	list, err := f.s.ListFilingTransportEvents(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID)
	if err != nil || len(list) != 1 {
		t.Fatalf("transport events: %+v %v", list, err)
	}
	// Form and due date are stored only with the rule pack they came from; nothing is defaulted.
	if first.FormCode != "" || first.DueDate != "" || first.RulePackRef != "" {
		t.Errorf("form / due date were invented: %+v", first)
	}
}

func TestListShareFilingReviews_ScopedToTheChangeAndOptionallyToOneSubmission(t *testing.T) {
	f := newShareFixture(t, 1000)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	other := f.run(t, domain.ShareTxnIssue, 100, "", "bob", "2026-01-11")
	sub := domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, SubmittedOn: "2026-01-20", RegistryRef: "REG-1"}
	first, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "filer", sub)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	rv := f.review(t, issue.TxnID, first.FilingID, "reviewer")

	all, err := f.s.ListShareFilingReviews(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "")
	if err != nil || len(all) != 1 || all[0].ReviewID != rv.ReviewID || all[0].ReviewedBy != "reviewer" || all[0].DocumentCheck != "VERIFIED" {
		t.Fatalf("list: %+v %v", all, err)
	}
	one, err := f.s.ListShareFilingReviews(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID)
	if err != nil || len(one) != 1 {
		t.Fatalf("one submission: %+v %v", one, err)
	}
	none, err := f.s.ListShareFilingReviews(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "sfl-nope")
	if err != nil || len(none) != 0 {
		t.Fatalf("another submission: %+v %v", none, err)
	}
	// Another change of the same tenant has none of these reviews, and another tenant cannot read the change at all.
	if got, err := f.s.ListShareFilingReviews(f.ctx, domain.ShareFilingSubjectTxn, other.TxnID, ""); err != nil || len(got) != 0 {
		t.Errorf("another change: %+v %v", got, err)
	}
	if _, err := f.s.ListShareFilingReviews(tenantCtx("tenant-b"), domain.ShareFilingSubjectTxn, issue.TxnID, ""); err == nil {
		t.Error("another tenant listed the reviews")
	}
}
