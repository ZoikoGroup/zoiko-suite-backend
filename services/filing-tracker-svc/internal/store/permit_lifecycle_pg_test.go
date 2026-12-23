package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// Round-2 directive Q1 acceptance tests against a real Postgres (run as a superuser, so RLS is NOT proven here; the
// tenant-isolation assertions below only check that every query carries the tenant).

const q1Digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var (
	checker  = store.EventMeta{ActorID: "checker-1", CorrelationID: "corr-2"}
	legalTwo = store.EventMeta{ActorID: "legal-2", CorrelationID: "corr-3"}
)

func q1Event(t *testing.T, s *store.PgStore, ctx context.Context, id, typ string) map[string]interface{} {
	t.Helper()
	evs, err := s.ListPermitEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].EventType == typ {
			return evs[i].Detail
		}
	}
	t.Fatalf("no %s event in %+v", typ, evs)
	return nil
}

func q1Req(kind, authority, evidence string) domain.ChangeRequestInput {
	return domain.ChangeRequestInput{Kind: kind, Reason: "regulator action", EffectiveOn: "2026-06-01", AuthorityAction: authority, EvidenceRef: evidence}
}

func TestQ1_RejectionIsFinalAndRecordedAgainstEvidence(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, false, "")
	if _, err := s.SubmitPermitApplication(ctx, p.PermitID, domain.SubmitApplicationRequest{SubmissionRef: "SUB-1", SubmittedOn: "2026-05-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	got, err := s.RejectPermitApplication(ctx, p.PermitID, domain.RejectApplicationRequest{Reason: "incomplete", DecidedOn: "2026-06-01", EvidenceRef: "decision-letter", EvidenceDigest: q1Digest}, "2026-06-01", pm)
	if err != nil || got.Status != domain.PermitRejected || !got.Status.Final() {
		t.Fatalf("reject: %v %+v", err, got)
	}
	if _, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "X", IssuedOn: "2026-06-01", ValidFrom: "2026-06-01", EvidenceRef: "d"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("granting a rejected application: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permits SET status = 'ACTIVE'`); err == nil {
		t.Fatal("database let a rejected permit be changed")
	}
	ev, _ := s.ListPermitEvidence(ctx, p.PermitID)
	if len(ev) != 1 || ev[0].EvidenceDigest != q1Digest || ev[0].VerificationStatus != "NOT_CHECKED" || ev[0].EvidenceRole != "AUTHORITY_ACTION" {
		t.Fatalf("rejection evidence: %+v", ev)
	}
	// a granted permit cannot be "rejected"
	act := newPermit(t, s, ctx, true, "2027-01-01")
	if _, err := s.RejectPermitApplication(ctx, act.PermitID, domain.RejectApplicationRequest{Reason: "r", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("rejecting an active permit: %v", err)
	}
}

func TestQ1_MakerChecker_PermittedAndDeniedTransitions(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	other := middleware.WithTenant(context.Background(), "tenant-b")
	p := newPermit(t, s, ctx, true, "2027-01-01")

	// denied: reinstating an ACTIVE permit, suspending a permit with no evidence when the authority ordered it (DB check)
	if _, err := s.RequestPermitChange(ctx, p.PermitID, q1Req("REINSTATE", "ENTITY_INITIATED", ""), "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("reinstate an active permit: %v", err)
	}
	if err := execTenant(t, pool, `INSERT INTO permit_change_requests (request_id, tenant_id, permit_id, kind, reason, authority_action, base_version, requested_by)
		VALUES ('x','tenant-a','`+p.PermitID+`','SUSPEND','r','AUTHORITY_ORDERED',1,'a')`); err == nil {
		t.Fatal("database accepted an authority-ordered change with no evidence")
	}

	// permitted: suspend by request and independent approval
	r, err := s.RequestPermitChange(ctx, p.PermitID, q1Req("SUSPEND", "AUTHORITY_ORDERED", "suspension-notice"), "2026-06-01", pm)
	if err != nil || r.Status != "PENDING" || r.BaseVersion != p.RowVersion {
		t.Fatalf("request: %v %+v", err, r)
	}
	if _, err := s.RequestPermitChange(ctx, p.PermitID, q1Req("SUSPEND", "ENTITY_INITIATED", ""), "2026-06-01", legalTwo); !errors.Is(err, domain.ErrPermitChangeDuplicate) {
		t.Fatalf("duplicate pending request: %v", err)
	}
	if got, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01"); got.Status != domain.PermitActive {
		t.Fatal("a request alone changed the permit")
	}
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitIndependence) {
		t.Fatalf("requester approving their own request: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permit_change_requests SET status = 'APPROVED', decided_by = requested_by, decided_at = now()`); err == nil {
		t.Fatal("database accepted a self-approved request")
	}
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, "pcr-missing", domain.ChangeDecision{}, "2026-06-01", checker); !errors.Is(err, domain.ErrPermitChangeNotFound) {
		t.Fatalf("missing request: %v", err)
	}
	if list, _ := s.ListPermitChangeRequests(other, p.PermitID); len(list) != 0 {
		t.Fatalf("another tenant sees the request: %+v", list)
	}
	req, got, err := s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{Note: "ok"}, "2026-06-01", checker)
	if err != nil || got.Status != domain.PermitSuspended || req.Status != "APPROVED" || req.DecidedBy != "checker-1" || got.StatusChangedBy != "checker-1" {
		t.Fatalf("approve: %v %+v %+v", err, req, got)
	}
	d := q1Event(t, s, ctx, p.PermitID, "permit.suspended")
	if d["maker_checker"] != true || d["requested_by"] != "legal-1" || d["approved_by"] != "checker-1" || d["authority_action"] != "AUTHORITY_ORDERED" {
		t.Errorf("event does not record maker-checker: %+v", d)
	}
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{}, "2026-06-01", legalTwo); !errors.Is(err, domain.ErrPermitChangeNotPending) {
		t.Fatalf("approving twice: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permit_change_requests SET decision_note = 'edited'`); err == nil {
		t.Fatal("database let a decided request be edited")
	}
	// denied: suspending a suspended permit
	if _, err := s.RequestPermitChange(ctx, p.PermitID, q1Req("SUSPEND", "ENTITY_INITIATED", ""), "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("suspend twice: %v", err)
	}
	// permitted: reinstate; declined revoke leaves the permit alone; approved revoke is final
	ri, _ := s.RequestPermitChange(ctx, p.PermitID, q1Req("REINSTATE", "AUTHORITY_ORDERED", "lift-notice"), "2026-06-01", pm)
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, ri.RequestID, domain.ChangeDecision{}, "2026-06-01", checker); err != nil {
		t.Fatalf("reinstate: %v", err)
	}
	rv, _ := s.RequestPermitChange(ctx, p.PermitID, q1Req("REVOKE", "AUTHORITY_ORDERED", "revocation"), "2026-06-01", pm)
	if _, err := s.DeclinePermitChange(ctx, p.PermitID, rv.RequestID, domain.ChangeDecision{}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitIndependence) {
		t.Fatalf("requester declining: %v", err)
	}
	dec, err := s.DeclinePermitChange(ctx, p.PermitID, rv.RequestID, domain.ChangeDecision{Note: "not yet"}, "2026-06-01", checker)
	if err != nil || dec.Status != "DECLINED" {
		t.Fatalf("decline: %v %+v", err, dec)
	}
	if cur, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01"); cur.Status != domain.PermitActive {
		t.Fatalf("a declined request changed the permit: %s", cur.Status)
	}
	rv2, _ := s.RequestPermitChange(ctx, p.PermitID, q1Req("REVOKE", "AUTHORITY_ORDERED", "revocation-2"), "2026-06-01", pm)
	if _, fin, err := s.ApprovePermitChange(ctx, p.PermitID, rv2.RequestID, domain.ChangeDecision{}, "2026-06-01", checker); err != nil || fin.Status != domain.PermitRevoked {
		t.Fatalf("revoke: %v %+v", err, fin)
	}
	if _, err := s.RequestPermitChange(ctx, p.PermitID, q1Req("SUSPEND", "ENTITY_INITIATED", ""), "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("changing a revoked permit: %v", err)
	}
	if n := len(mustList(t, s, ctx, p.PermitID)); n != 4 {
		t.Errorf("request history has %d rows, want 4", n)
	}
}

func mustList(t *testing.T, s *store.PgStore, ctx context.Context, id string) []domain.PermitChangeRequest {
	t.Helper()
	l, err := s.ListPermitChangeRequests(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestQ1_StaleRevisionIsRefused(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2027-01-01")

	// a request bound to a version the permit has already left
	if _, err := s.RequestPermitChange(store.WithExpectedVersion(ctx, p.RowVersion+7), p.PermitID, q1Req("SUSPEND", "ENTITY_INITIATED", ""), "2026-06-01", pm); err == nil {
		t.Fatal("a request with a wrong expected_version was accepted")
	} else {
		var vc *domain.VersionConflictError
		if !errors.As(err, &vc) || vc.Current != p.RowVersion {
			t.Fatalf("want version conflict at %d, got %v", p.RowVersion, err)
		}
	}
	r, err := s.RequestPermitChange(store.WithExpectedVersion(ctx, p.RowVersion), p.PermitID, q1Req("SUSPEND", "ENTITY_INITIATED", ""), "2026-06-01", pm)
	if err != nil {
		t.Fatal(err)
	}
	// the permit moves (a renewal application bumps row_version) after the request was raised
	if _, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-1", AppliedOn: "2026-05-30"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{}, "2026-06-01", checker)
	var vc *domain.VersionConflictError
	if !errors.As(err, &vc) || vc.Expected != r.BaseVersion || vc.Current <= r.BaseVersion {
		t.Fatalf("stale approval: %v", err)
	}
	cur, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	if cur.Status != domain.PermitActive {
		t.Fatal("a stale approval changed the permit")
	}
	// the caller's own expected_version is checked too
	if _, _, err := s.ApprovePermitChange(store.WithExpectedVersion(ctx, 1), p.PermitID, r.RequestID, domain.ChangeDecision{}, "2026-06-01", checker); !errors.As(err, &vc) {
		t.Fatalf("wrong expected_version on approve: %v", err)
	}
}

func TestQ1_RenewalRequestNeverExtendsAndCannotBeDuplicated(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2026-07-01")

	got, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-1", AppliedOn: "2026-06-01"}, "2026-06-01", pm)
	if err != nil || got.ExpiresOn != "2026-07-01" || got.EffectiveStatus != "RENEWAL_PENDING" {
		t.Fatalf("renewal application: %v %+v", err, got)
	}
	// still pending: a second application, same or different reference, is refused and nothing changes
	for _, ref := range []string{"RA-1", "RA-2"} {
		if _, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: ref, AppliedOn: "2026-06-02"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitRenewalPending) {
			t.Fatalf("duplicate renewal %s: %v", ref, err)
		}
	}
	if cur, _ := s.GetPermit(ctx, p.PermitID, "2026-06-02"); cur.ExpiresOn != "2026-07-01" || cur.RenewalApplicationRef != "RA-1" {
		t.Fatalf("a duplicate renewal rewrote the permit: %+v", cur)
	}
	// the grant, recorded against evidence, is what moves the date
	renewed, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2028-07-01", RenewedOn: "2026-06-20", EvidenceRef: "renewed-permit"}, "2026-06-20", pm)
	if err != nil || renewed.ExpiresOn != "2028-07-01" {
		t.Fatalf("renew: %v %+v", err, renewed)
	}
	// an application reference is used once, even after its application was granted
	if _, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-1", AppliedOn: "2027-01-01"}, "2027-01-01", pm); !errors.Is(err, domain.ErrPermitRenewalPending) {
		t.Fatalf("reusing an application reference: %v", err)
	}
	hist, err := s.ListPermitRenewals(ctx, p.PermitID)
	if err != nil || len(hist) != 2 || hist[0].Event != "APPLIED" || hist[0].NewExpiresOn != "" || hist[1].Event != "GRANTED" ||
		hist[1].PreviousExpiresOn != "2026-07-01" || hist[1].NewExpiresOn != "2028-07-01" || hist[1].EvidenceRef != "renewed-permit" {
		t.Fatalf("renewal history: %v %+v", err, hist)
	}
	if err := execTenant(t, pool, `UPDATE permit_renewals SET new_expires_on = '2099-01-01'`); err == nil {
		t.Fatal("database let renewal history be edited")
	}
}

func TestQ1_ConflictingRegulatorEvidence(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2027-01-01")
	fact := func(who store.EventMeta, source, value string) (*domain.AuthorityFact, *domain.PermitConflict) {
		t.Helper()
		f, c, err := s.RecordAuthorityFact(ctx, p.PermitID, domain.AuthorityFactRequest{Field: "EXPIRES_ON", Value: value, Source: source, EvidenceRef: "ev-" + source, EvidenceDigest: q1Digest}, "2026-06-01", who)
		if err != nil {
			t.Fatalf("fact: %v", err)
		}
		return f, c
	}
	fa, c := fact(pm, "Licensing portal", "2027-01-01")
	if c != nil {
		t.Fatal("a first fact cannot conflict")
	}
	if _, c := fact(pm, "Licensing portal", "2027-01-01"); c != nil {
		t.Fatal("an agreeing fact opened a conflict")
	}
	fb, conflict := fact(checker, "Gazette", "2027-06-30")
	if conflict == nil || conflict.Status != "OPEN" || conflict.RoutedTo != "LEGAL" || conflict.FactA.Value != "2027-01-01" || conflict.FactB.FactID != fb.FactID {
		t.Fatalf("conflict not opened: %+v", conflict)
	}
	cur, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	if cur.ConflictStatus != domain.ConflictAuthority || !cur.CertificationBlocked || cur.Status != domain.PermitActive || cur.ExpiresOn != "2027-01-01" {
		t.Fatalf("conflict is an axis beside the status and must not edit the permit: %+v", cur)
	}
	det, _ := s.GetPermitDetail(ctx, p.PermitID, "2026-06-01")
	if !det.Assurance.CertificationBlocked || det.Assurance.OpenConflicts != 1 || det.Assurance.ValidityEstablished {
		t.Fatalf("assurance: %+v", det.Assurance)
	}
	d := q1Event(t, s, ctx, p.PermitID, "permit.authority_conflict_raised")
	if d["routed_to"] != "LEGAL" || d["certification_blocked"] != true || d["deadlines_and_alerts_unchanged"] != true {
		t.Errorf("conflict event: %+v", d)
	}

	// affected steps are blocked; protective ones are not
	if _, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2030-01-01", RenewedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitAuthorityConflict) {
		t.Fatalf("renewing under conflict: %v", err)
	}
	vr, _ := s.RequestPermitChange(ctx, p.PermitID, domain.ChangeRequestInput{Kind: "VARIATION", Reason: "r", EffectiveOn: "2026-06-01", AuthorityAction: "AUTHORITY_ORDERED",
		EvidenceRef: "var", Payload: domain.ChangePayload{NewExpiresOn: "2030-01-01"}}, "2026-06-01", pm)
	cur2, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	_ = cur2
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, vr.RequestID, domain.ChangeDecision{}, "2026-06-01", checker); !errors.Is(err, domain.ErrPermitAuthorityConflict) {
		t.Fatalf("variation under conflict: %v", err)
	}

	// the original facts are preserved and cannot be edited
	facts, _ := s.ListAuthorityFacts(ctx, p.PermitID)
	if len(facts) != 3 || facts[0].FactID != fa.FactID || facts[0].Value != "2027-01-01" {
		t.Fatalf("facts: %+v", facts)
	}
	if err := execTenant(t, pool, `UPDATE permit_authority_facts SET value = '2099-01-01'`); err == nil {
		t.Fatal("database let an authority fact be edited")
	}
	if err := execTenant(t, pool, `UPDATE permit_conflicts SET field = 'STATUS'`); err == nil {
		t.Fatal("database let the original facts of a conflict be edited")
	}

	// a further differing fact while the conflict is open is kept, and opens no second conflict
	if _, c := fact(pm, "Regional office", "2028-01-01"); c != nil {
		t.Fatal("a second conflict opened for the same field")
	}

	// independent resolution only
	rr := domain.ResolveConflictRequest{Resolution: "the Gazette entry is authoritative", EvidenceRef: "reg-letter", AcceptedFactID: fb.FactID}
	for _, who := range []store.EventMeta{checker, pm} { // raiser and recorder of fact A
		if _, err := s.ResolvePermitConflict(ctx, p.PermitID, conflict.ConflictID, rr, "2026-06-01", who); !errors.Is(err, domain.ErrPermitIndependence) {
			t.Fatalf("%s resolving: %v", who.ActorID, err)
		}
	}
	if _, err := s.ResolvePermitConflict(ctx, p.PermitID, conflict.ConflictID, domain.ResolveConflictRequest{Resolution: "x", EvidenceRef: "e", AcceptedFactID: "paf-none"}, "2026-06-01", legalTwo); !errors.Is(err, domain.ErrPermitBadAcceptedFact) {
		t.Fatalf("accepting a fact that is not part of the conflict: %v", err)
	}
	res, err := s.ResolvePermitConflict(ctx, p.PermitID, conflict.ConflictID, rr, "2026-06-01", legalTwo)
	if err != nil || res.Status != "RESOLVED" || res.ResolvedBy != "legal-2" || res.AcceptedFactID != fb.FactID || res.FactA.Value != "2027-01-01" || res.FactB.Value != "2027-06-30" {
		t.Fatalf("resolve: %v %+v", err, res)
	}
	if _, err := s.ResolvePermitConflict(ctx, p.PermitID, conflict.ConflictID, rr, "2026-06-01", legalTwo); !errors.Is(err, domain.ErrPermitConflictResolved) {
		t.Fatalf("resolving twice: %v", err)
	}
	after, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	if after.ConflictStatus != domain.ConflictNone || after.CertificationBlocked || after.ExpiresOn != "2027-01-01" {
		t.Fatalf("after resolution the axis clears but the permit values are untouched: %+v", after)
	}
	if got := q1Event(t, s, ctx, p.PermitID, "permit.authority_conflict_resolved"); got["permit_values_unchanged"] != true {
		t.Errorf("resolution event: %+v", got)
	}
	// a fact now agreeing with the accepted one is quiet; a differing one conflicts against the accepted fact
	if _, c := fact(pm, "Gazette follow-up", "2027-06-30"); c != nil {
		t.Fatal("a fact agreeing with the accepted fact opened a conflict")
	}
	if _, c := fact(pm, "Portal v2", "2026-12-31"); c == nil || c.FactA.Value != "2027-06-30" {
		t.Fatalf("a differing fact must conflict with the accepted fact: %+v", c)
	}
	// a final permit takes no further facts
	if _, _, err := s.RecordAuthorityFact(ctx, newPermitRevoked(t, s, ctx), domain.AuthorityFactRequest{Field: "STATUS", Value: "ACTIVE", Source: "x", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("fact on a final permit: %v", err)
	}
}

func newPermitRevoked(t *testing.T, s *store.PgStore, ctx context.Context) string {
	t.Helper()
	p := newPermit(t, s, ctx, true, "2027-01-01")
	if _, err := s.RevokePermit(ctx, p.PermitID, domain.StatusChangeRequest{Reason: "r", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	return p.PermitID
}

func TestQ1_UnverifiedEvidenceDoesNotEstablishValidity(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site", Authority: "City", JurisdictionID: "GB"}
	if err := s.CreatePermit(ctx, p, pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "OP-7", IssuedOn: "2026-01-01", ValidFrom: "2026-01-01", ExpiresOn: "2027-01-01",
		EvidenceRef: "grant-doc", EvidenceDigest: q1Digest, IssuedPrecision: "DAY", ExpiryPrecision: "MONTH"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	det, _ := s.GetPermitDetail(ctx, p.PermitID, "2026-06-01")
	if det.IssuedPrecision != "DAY" || det.ExpiryPrecision != "MONTH" || det.ValidFromPrecision != "UNSTATED" {
		t.Errorf("precision: %+v", det.Permit)
	}
	if a := det.Assurance; a.EvidenceVerification != "NOT_CHECKED" || a.ValidityEstablished || !strings.Contains(strings.Join(a.ValidityGaps, ","), "GRANT_EVIDENCE_NOT_CHECKED") {
		t.Fatalf("an ACTIVE permit with unverified evidence must not read as established: %+v", a)
	}
	ev, _ := s.ListPermitEvidence(ctx, p.PermitID)
	if len(ev) != 1 || ev[0].EvidenceRole != "GRANT" || ev[0].VerificationStatus != "NOT_CHECKED" {
		t.Fatalf("grant evidence: %+v", ev)
	}
	v := domain.VerifyEvidenceRequest{Status: "VERIFIED"}
	if _, err := s.VerifyPermitEvidence(ctx, p.PermitID, ev[0].EvidenceID, v, pm); !errors.Is(err, domain.ErrPermitIndependence) {
		t.Fatalf("the person who linked the evidence verifying it: %v", err)
	}
	if err := execTenant(t, pool, `INSERT INTO permit_evidence_verifications (verification_id, tenant_id, permit_id, evidence_id, status, verified_by)
		VALUES ('v','tenant-a','`+p.PermitID+`','`+ev[0].EvidenceID+`','VERIFIED','legal-1')`); err == nil {
		t.Fatal("database accepted a self-verification")
	}
	if _, err := s.VerifyPermitEvidence(ctx, p.PermitID, "pre-none", v, checker); !errors.Is(err, domain.ErrPermitEvidenceNotFound) {
		t.Fatalf("missing evidence: %v", err)
	}
	// evidence with no digest cannot be verified
	nd, err := s.AddPermitEvidence(ctx, p.PermitID, domain.AddPermitEvidenceRequest{DocumentRef: "photo"}, pm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyPermitEvidence(ctx, p.PermitID, nd.EvidenceID, v, checker); !errors.Is(err, domain.ErrPermitEvidenceNoDigest) {
		t.Fatalf("verifying digest-less evidence: %v", err)
	}
	// no vault is connected: VERIFIED is impossible and nothing is recorded (S8)
	var ce *domain.EvidenceCheckError
	if _, err := s.VerifyPermitEvidence(ctx, p.PermitID, ev[0].EvidenceID, v, checker); !errors.As(err, &ce) || ce.Code != domain.CheckNotConnected {
		t.Fatalf("verifying with no vault connected: %v", err)
	}
	if d, _ := s.GetPermitDetail(ctx, p.PermitID, "2026-06-01"); d.Assurance.EvidenceVerification != "NOT_CHECKED" {
		t.Fatalf("a refused verification was recorded: %+v", d.Assurance)
	}
	s.WithObjectVerifier(fakeVault{"grant-doc": {Found: true, ObjectVersion: "v3", RecomputedDigest: q1Digest}})
	got, err := s.VerifyPermitEvidence(ctx, p.PermitID, ev[0].EvidenceID, v, checker)
	if err != nil {
		t.Fatalf("independent verification: %v", err)
	}
	if got.VerifiedBy != "checker-1" || got.VaultObjectVersion != "v3" || got.VaultDigest != q1Digest || got.CheckResult != "VERIFIED" {
		t.Fatalf("the verification must record the independent verifier, vault version and digest: %+v", got)
	}
	det, _ = s.GetPermitDetail(ctx, p.PermitID, "2026-06-01")
	if a := det.Assurance; a.EvidenceVerification != "VERIFIED" || !a.ValidityEstablished || len(a.ValidityGaps) != 0 {
		t.Fatalf("verified grant evidence on an ACTIVE permit within its dates: %+v", a)
	}
	// the same permit read after its stored expiry date is no longer established, and a later rejection overrides
	late, _ := s.GetPermitDetail(ctx, p.PermitID, "2027-02-01")
	if late.Assurance.ValidityEstablished || !strings.Contains(strings.Join(late.Assurance.ValidityGaps, ","), "PAST_STORED_EXPIRY_DATE") {
		t.Errorf("past the stored expiry: %+v", late.Assurance)
	}
	if _, err := s.VerifyPermitEvidence(ctx, p.PermitID, ev[0].EvidenceID, domain.VerifyEvidenceRequest{Status: "REJECTED", Note: "digest does not match"}, legalTwo); err != nil {
		t.Fatal(err)
	}
	det, _ = s.GetPermitDetail(ctx, p.PermitID, "2026-06-01")
	if det.Assurance.EvidenceVerification != "REJECTED" || det.Assurance.ValidityEstablished {
		t.Fatalf("rejected evidence: %+v", det.Assurance)
	}
}

func q1Filing(t *testing.T, s *store.PgStore, ctx context.Context, entity, period string) string {
	t.Helper()
	f := &domain.FilingRequirement{LegalEntityID: entity, JurisdictionID: "GB", FilingAuthority: "HMRC", FilingType: "VAT_RETURN", PeriodKey: period, DueDate: "2026-12-31", CreatedBy: "p1"}
	if err := s.Create(ctx, f, meta); err != nil {
		t.Fatalf("filing: %v", err)
	}
	return f.FilingID
}

func TestQ1_FilingLinksStayInTheSameEntityAndAreVersioned(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	other := middleware.WithTenant(context.Background(), "tenant-b")
	p := newPermit(t, s, ctx, true, "2027-01-01") // entity le-1
	same := q1Filing(t, s, ctx, "le-1", "2026Q1")
	wrong := q1Filing(t, s, ctx, "le-2", "2026Q1")
	foreign := q1Filing(t, s, other, "le-1", "2026Q1")

	if _, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: wrong, Relation: "RENEWAL"}, pm); !errors.Is(err, domain.ErrPermitLinkScope) {
		t.Fatalf("wrong-entity link: %v", err)
	}
	if _, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: foreign, Relation: "RENEWAL"}, pm); !errors.Is(err, domain.ErrPermitFilingNotFound) {
		t.Fatalf("another tenant's filing: %v", err)
	}
	if _, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: "flg-none", Relation: "RENEWAL"}, pm); !errors.Is(err, domain.ErrPermitFilingNotFound) {
		t.Fatalf("missing filing: %v", err)
	}
	if l, _ := s.ListPermitFilingLinks(ctx, p.PermitID, true); len(l) != 0 {
		t.Fatalf("a refused link left a row: %+v", l)
	}
	l1, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: same, Relation: "RENEWAL", Reason: "renewal return"}, pm)
	if err != nil || l1.LinkVersion != 1 || l1.State != "LINKED" {
		t.Fatalf("link: %v %+v", err, l1)
	}
	if _, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: same, Relation: "OTHER"}, pm); !errors.Is(err, domain.ErrPermitLinkExists) {
		t.Fatalf("linking twice: %v", err)
	}
	// a second permit may link the same filing (multiple permits and filings may relate)
	p2 := newPermit(t, s, ctx, true, "2028-01-01")
	if _, err := s.LinkPermitFiling(ctx, p2.PermitID, domain.FilingLinkRequest{FilingID: same, Relation: "REPORTING"}, pm); err != nil {
		t.Fatalf("a second permit linking the same filing: %v", err)
	}
	if _, err := s.UnlinkPermitFiling(ctx, p.PermitID, "flg-none", domain.UnlinkRequest{Reason: "r"}, pm); !errors.Is(err, domain.ErrPermitNotLinked) {
		t.Fatalf("unlinking what is not linked: %v", err)
	}
	if u, err := s.UnlinkPermitFiling(ctx, p.PermitID, same, domain.UnlinkRequest{Reason: "linked in error"}, pm); err != nil || u.LinkVersion != 2 || u.State != "UNLINKED" {
		t.Fatalf("unlink: %v %+v", err, u)
	}
	if cur, _ := s.ListPermitFilingLinks(ctx, p.PermitID, false); len(cur) != 0 {
		t.Fatalf("current links after unlink: %+v", cur)
	}
	if l3, err := s.LinkPermitFiling(ctx, p.PermitID, domain.FilingLinkRequest{FilingID: same, Relation: "CONDITION"}, pm); err != nil || l3.LinkVersion != 3 {
		t.Fatalf("relink: %v %+v", err, l3)
	}
	hist, _ := s.ListPermitFilingLinks(ctx, p.PermitID, true)
	if len(hist) != 3 || hist[0].State != "LINKED" || hist[1].State != "UNLINKED" || hist[1].Reason != "linked in error" || hist[2].Relation != "CONDITION" {
		t.Fatalf("lineage: %+v", hist)
	}
	if cur, _ := s.ListPermitFilingLinks(ctx, p.PermitID, false); len(cur) != 1 || cur[0].LinkVersion != 3 {
		t.Fatalf("current: %+v", cur)
	}
	if err := execTenant(t, pool, `DELETE FROM permit_filing_links`); err == nil {
		t.Fatal("database let link lineage be deleted")
	}
}

func TestQ1_ExpirySweepPreservesDeadlinesAndNeverChangesStatus(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2026-07-01")
	day := func(d string) time.Time { x, _ := time.Parse("2006-01-02", d); return x }
	// a contested permit keeps its alerts, and the notice says so
	if _, _, err := s.RecordAuthorityFact(ctx, p.PermitID, domain.AuthorityFactRequest{Field: "EXPIRES_ON", Value: "2026-07-01", Source: "portal", EvidenceRef: "e1"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	if _, c, err := s.RecordAuthorityFact(ctx, p.PermitID, domain.AuthorityFactRequest{Field: "EXPIRES_ON", Value: "2026-09-01", Source: "gazette", EvidenceRef: "e2"}, "2026-06-01", checker); err != nil || c == nil {
		t.Fatalf("conflict: %v %v", err, c)
	}
	if n, err := s.SweepPermitDates(context.Background(), day("2026-06-10"), 100); err != nil || n != 1 {
		t.Fatalf("renewal notice under conflict: %d %v", n, err)
	}
	if d := q1Event(t, s, ctx, p.PermitID, "permit.renewal_due"); d["authority_conflict"] != true || d["expires_on"] != "2026-07-01" {
		t.Errorf("notice: %+v", d)
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-06-10"), 100); n != 0 {
		t.Fatalf("the notice repeated: %d", n)
	}
	// past the date: a DATE_ONLY notice, the status stays ACTIVE and the expiry date is not moved
	if n, err := s.SweepPermitDates(context.Background(), day("2026-07-05"), 100); err != nil || n != 1 {
		t.Fatalf("expired notice: %d %v", n, err)
	}
	if d := q1Event(t, s, ctx, p.PermitID, "permit.expired"); d["basis"] != "DATE_ONLY" {
		t.Errorf("expired notice: %+v", d)
	}
	cur, _ := s.GetPermit(ctx, p.PermitID, "2026-07-05")
	if cur.Status != domain.PermitActive || cur.EffectiveStatus != "EXPIRED" || cur.ExpiresOn != "2026-07-01" || cur.ExpiryBasis != "DATE_ONLY" {
		t.Fatalf("sweep changed the permit: %+v", cur)
	}
	// a pending renewal request still does not extend the date, so the sweep still reports the stored one
	q := newPermit(t, s, ctx, true, "2026-07-10")
	if _, err := s.RecordRenewalApplication(ctx, q.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-Q", AppliedOn: "2026-07-01"}, "2026-07-01", pm); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-07-20"), 100); n != 1 {
		t.Fatalf("expired notice for the permit with a pending renewal: %d", n)
	}
	if got, _ := s.GetPermit(ctx, q.PermitID, "2026-07-20"); got.ExpiresOn != "2026-07-10" {
		t.Fatalf("a pending renewal moved the date: %+v", got)
	}
}

func TestQ1_AuthoritativeCorrectionAndVariation(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2026-07-01") // permit_no OP-1, issued/valid_from 2025-01-01

	// a correction that would leave inconsistent dates is refused before any approval
	bad := domain.ChangeRequestInput{Kind: "CORRECTION", Reason: "typo", EffectiveOn: "2026-06-01", AuthorityAction: "AUTHORITY_ORDERED", EvidenceRef: "cert", Payload: domain.ChangePayload{ExpiresOn: "2024-01-01"}}
	if _, err := s.RequestPermitChange(ctx, p.PermitID, bad, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitCorrectionInvalid) {
		t.Fatalf("inconsistent correction: %v", err)
	}
	in := domain.ChangeRequestInput{Kind: "CORRECTION", Reason: "authority certificate shows another expiry", EffectiveOn: "2026-06-01", AuthorityAction: "AUTHORITY_ORDERED",
		EvidenceRef: "cert-2", EvidenceDigest: q1Digest, Payload: domain.ChangePayload{PermitNo: "OP-1A", ExpiresOn: "2026-09-30", ExpiryPrecision: "DAY"}}
	r, err := s.RequestPermitChange(ctx, p.PermitID, in, "2026-06-01", pm)
	if err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01"); cur.ExpiresOn != "2026-07-01" || cur.PermitNo != "OP-1" {
		t.Fatal("the request edited the permit before approval")
	}
	if _, _, err := s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitIndependence) {
		t.Fatalf("self-approved correction: %v", err)
	}
	_, got, err := s.ApprovePermitChange(ctx, p.PermitID, r.RequestID, domain.ChangeDecision{Note: "certificate seen"}, "2026-06-01", checker)
	if err != nil || got.PermitNo != "OP-1A" || got.ExpiresOn != "2026-09-30" || got.ExpiryPrecision != "DAY" || got.IssuedOn != "2025-01-01" {
		t.Fatalf("correction: %v %+v", err, got)
	}
	d := q1Event(t, s, ctx, p.PermitID, "permit.corrected")
	ch, _ := d["changes"].(map[string]interface{})
	exp, _ := ch["expires_on"].(map[string]interface{})
	no, _ := ch["permit_no"].(map[string]interface{})
	if exp["from"] != "2026-07-01" || exp["to"] != "2026-09-30" || no["from"] != "OP-1" || no["to"] != "OP-1A" {
		t.Fatalf("the original values must be preserved in the event: %+v", d)
	}
	if _, ok := ch["issued_on"]; ok {
		t.Errorf("an unchanged field is listed as changed: %+v", ch)
	}
	if reqs := mustList(t, s, ctx, p.PermitID); reqs[0].Payload.ExpiresOn != "2026-09-30" || reqs[0].EvidenceDigest != q1Digest || reqs[0].Status != "APPROVED" {
		t.Fatalf("request not kept: %+v", reqs[0])
	}
	ev, _ := s.ListPermitEvidence(ctx, p.PermitID)
	if last := ev[len(ev)-1]; last.DocumentRef != "cert-2" || last.EvidenceRole != "AUTHORITY_ACTION" || last.EvidenceDigest != q1Digest {
		t.Fatalf("correction evidence: %+v", last)
	}

	// variation: expiry, a condition and a scope item, all recorded against the authority notice
	v := domain.ChangeRequestInput{Kind: "VARIATION", Reason: "authority varied the permit", EffectiveOn: "2026-06-01", AuthorityAction: "AUTHORITY_ORDERED", EvidenceRef: "variation-notice",
		Payload: domain.ChangePayload{NewExpiresOn: "2026-12-31", AddConditions: []domain.AddConditionRequest{{Description: "Quarterly report", DueDate: "2026-10-01"}},
			AddScope: []domain.AddScopeItemRequest{{Kind: "SITE", Value: "Unit 4"}}}}
	vr, err := s.RequestPermitChange(ctx, p.PermitID, v, "2026-06-01", pm)
	if err != nil {
		t.Fatal(err)
	}
	if conds, _ := s.ListPermitConditions(ctx, p.PermitID, "2026-06-01"); len(conds) != 0 {
		t.Fatal("variation applied before approval")
	}
	_, got, err = s.ApprovePermitChange(ctx, p.PermitID, vr.RequestID, domain.ChangeDecision{}, "2026-06-01", legalTwo)
	if err != nil || got.ExpiresOn != "2026-12-31" {
		t.Fatalf("variation: %v %+v", err, got)
	}
	if conds, _ := s.ListPermitConditions(ctx, p.PermitID, "2026-06-01"); len(conds) != 1 || conds[0].Description != "Quarterly report" {
		t.Fatalf("conditions: %+v", conds)
	}
	if sc, _ := s.ListPermitScope(ctx, p.PermitID); len(sc) != 1 || sc[0].Value != "Unit 4" {
		t.Fatalf("scope: %+v", sc)
	}
	if vd := q1Event(t, s, ctx, p.PermitID, "permit.varied"); vd["previous_expires_on"] != "2026-09-30" || vd["new_expires_on"] != "2026-12-31" {
		t.Errorf("variation event: %+v", vd)
	}
	// a final permit cannot be corrected
	fin := newPermitRevoked(t, s, ctx)
	if _, err := s.RequestPermitChange(ctx, fin, in, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("correcting a revoked permit: %v", err)
	}
}
