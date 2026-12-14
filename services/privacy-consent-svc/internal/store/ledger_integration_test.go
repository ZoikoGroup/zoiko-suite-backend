package store

import (
	"testing"
	"time"

	"zoiko.io/privacy-consent-svc/internal/domain"
)

func TestLedger_PG_DerivedStatusLatestPerPairPagingAndIsolation(t *testing.T) {
	s, db := newStore(t)
	_ = db
	ctx := tctx(tenantA)
	nvA := noticeIn(t, s, tenantA, domain.NoticeStatusPublished).NoticeVersionID
	nvB := noticeIn(t, s, tenantB, domain.NoticeStatusPublished).NoticeVersionID

	granted := record(t, s, tenantA, creq("subj-granted", "marketing", nvA, "GRANTED"))
	denied := record(t, s, tenantA, creq("subj-denied", "marketing", nvA, "DENIED"))
	wd := record(t, s, tenantA, creq("subj-withdrawn", "marketing", nvA, "GRANTED"))
	inv := record(t, s, tenantA, creq("subj-invalid", "marketing", nvA, "GRANTED"))
	past := time.Now().UTC().Add(-time.Hour)
	expReq := creq("subj-expired", "marketing", nvA, "GRANTED")
	expReq.ExpiresAt = &past
	exp := record(t, s, tenantA, expReq)
	// A later receipt for the same pair supersedes the earlier one in the ledger.
	record(t, s, tenantA, creq("subj-regrant", "marketing", nvA, "DENIED"))
	regrant := record(t, s, tenantA, creq("subj-regrant", "marketing", nvA, "GRANTED"))
	other := record(t, s, tenantB, creq("subj-other-tenant", "marketing", nvB, "GRANTED"))

	if _, err := s.WithdrawConsent(ctx, wd.ConsentReceiptID, "WEB", "p", "c"); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if _, err := s.InvalidateConsent(ctx, inv.ConsentReceiptID, "fraud", "WEB", "p", "c"); err != nil {
		t.Fatalf("invalidate: %v", err)
	}

	page, err := s.ListLedger(ctx, domain.LedgerFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 6 {
		t.Fatalf("one row per subject/purpose for tenant A (6 pairs), got %d", len(page.Data))
	}
	byID := map[string]domain.LedgerEntry{}
	for _, e := range page.Data {
		byID[e.ConsentReceiptID] = e
		if e.ConsentReceiptID == other.ConsentReceiptID {
			t.Fatal("tenant B's receipt leaked into tenant A's ledger")
		}
	}
	want := map[string]domain.ConsentStatus{
		granted.ConsentReceiptID: domain.ConsentStatusGranted, denied.ConsentReceiptID: domain.ConsentStatusDenied,
		wd.ConsentReceiptID: domain.ConsentStatusWithdrawn, inv.ConsentReceiptID: domain.ConsentStatusInvalidated,
		exp.ConsentReceiptID: domain.ConsentStatusExpired, regrant.ConsentReceiptID: domain.ConsentStatusGranted,
	}
	for id, st := range want {
		if byID[id].Status != st {
			t.Errorf("receipt %s: status %q, want %q", id, byID[id].Status, st)
		}
		// The ledger and the single-pair resolver must agree.
		e := byID[id]
		if got := statusFor(t, s, tenantA, e.SubjectRef, e.PurposeID); got != e.Status {
			t.Errorf("ledger says %q but ResolveConsentStatus says %q for %s", e.Status, got, e.SubjectRef)
		}
	}
	if e := byID[wd.ConsentReceiptID]; e.PropagationState != domain.PropagationUnconfirmed || e.WithdrawnAt == nil || e.PropagationCorrelationID == nil {
		t.Errorf("a withdrawal must be UNCONFIRMED until something confirms it: %+v", e)
	}
	if e := byID[granted.ConsentReceiptID]; e.PropagationState != domain.PropagationNotApplicable {
		t.Errorf("propagation state of a non-withdrawn consent: %q", e.PropagationState)
	}

	if f, _ := s.ListLedger(ctx, domain.LedgerFilter{Status: domain.ConsentStatusWithdrawn}); len(f.Data) != 1 {
		t.Errorf("status filter: %d", len(f.Data))
	}
	if f, _ := s.ListLedger(ctx, domain.LedgerFilter{PurposeID: "nothing"}); len(f.Data) != 0 {
		t.Errorf("purpose filter: %d", len(f.Data))
	}

	seen := map[string]bool{}
	f := domain.LedgerFilter{Limit: 2}
	for i := 0; i < 10; i++ {
		p, err := s.ListLedger(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range p.Data {
			if seen[e.ConsentReceiptID] {
				t.Fatalf("row %s returned twice", e.ConsentReceiptID)
			}
			seen[e.ConsentReceiptID] = true
		}
		if p.NextCursor == "" {
			break
		}
		ts, id, err := DecodeLedgerCursor(p.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		f.AfterCreatedAt, f.AfterReceiptID = &ts, id
	}
	if len(seen) != 6 {
		t.Fatalf("paging must cover all 6 rows once, covered %d", len(seen))
	}

	sum, err := s.SummariseLedger(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 6 || sum.ByStatus["GRANTED"] != 2 || sum.ByStatus["WITHDRAWN"] != 1 || sum.ByStatus["EXPIRED"] != 1 ||
		sum.ByStatus["INVALIDATED"] != 1 || sum.ByStatus["DENIED"] != 1 || sum.WithdrawnNoPropagationEvidence != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	if sb, _ := s.SummariseLedger(tctx(tenantB), time.Now().UTC()); sb.Total != 1 {
		t.Fatalf("tenant B summary: %+v", sb)
	}
}
