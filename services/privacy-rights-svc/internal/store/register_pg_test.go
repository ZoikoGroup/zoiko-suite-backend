package store_test

import (
	"testing"
	"time"

	"zoiko.io/privacy-rights-svc/internal/domain"
	"zoiko.io/privacy-rights-svc/internal/store"
	"zoiko.io/privacy-rights-svc/internal/testdb"
)

func TestRegister_PG_FilterPageSummaryAndIsolation(t *testing.T) {
	db := testdb.Setup(t)
	st := newStore(db)
	a1, a2, a3 := create(t, st, tenantA), create(t, st, tenantA), create(t, st, tenantA)
	b1 := create(t, st, tenantB)
	ctx := ctxFor(tenantA)

	if _, _, err := st.RecordIdentityVerification(ctx, a1.RequestID, domain.RecordIdentityVerificationRequest{Verified: true, Method: "m"}, "p", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AttachDiscoveryManifest(ctx, a1.RequestID, domain.AttachDiscoveryManifestRequest{Domain: "crm", ContentHash: digest, CandidateCount: 2}, "p", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CloseRequest(ctx, a1.RequestID, domain.CloseRequestRequest{Outcome: domain.OutcomeFulfilled}, "p", nil); err != nil {
		t.Fatalf("close: %v", err)
	}

	all, err := st.ListRegister(ctx, domain.RegisterFilter{})
	if err != nil || len(all.Data) != 3 {
		t.Fatalf("tenant A should see exactly its 3 cases: %v %d", err, len(all.Data))
	}
	for _, e := range all.Data {
		if e.RequestID == b1.RequestID {
			t.Fatal("tenant B's case leaked into tenant A's register")
		}
		if e.DeadlineState != domain.DeadlineNotConfigured {
			t.Errorf("deadline state: %q", e.DeadlineState)
		}
	}
	var closed *domain.RegisterEntry
	for i := range all.Data {
		if all.Data[i].RequestID == a1.RequestID {
			closed = &all.Data[i]
		}
	}
	if closed == nil || closed.DiscoveryManifestCount != 1 || closed.OpenAgeDays != nil || closed.Status != domain.StatusClosed {
		t.Fatalf("closed case row: %+v", closed)
	}

	open, _ := st.ListRegister(ctx, domain.RegisterFilter{OpenOnly: true})
	if len(open.Data) != 2 {
		t.Fatalf("open-only: %d", len(open.Data))
	}
	if v, _ := st.ListRegister(ctx, domain.RegisterFilter{IdentityState: "VERIFIED"}); len(v.Data) != 1 {
		t.Fatalf("verified filter: %d", len(v.Data))
	}
	if v, _ := st.ListRegister(ctx, domain.RegisterFilter{IdentityState: "UNVERIFIED"}); len(v.Data) != 2 {
		t.Fatalf("unverified filter: %d", len(v.Data))
	}

	// Keyset paging walks every row exactly once.
	seen := map[string]bool{}
	f := domain.RegisterFilter{Limit: 1}
	for i := 0; i < 5; i++ {
		p, err := st.ListRegister(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range p.Data {
			if seen[e.RequestID] {
				t.Fatalf("row %s returned twice", e.RequestID)
			}
			seen[e.RequestID] = true
		}
		if p.NextCursor == "" {
			break
		}
		ts, id, err := store.DecodeRegisterCursor(p.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		f.AfterCreatedAt, f.AfterRequestID = &ts, id
	}
	if len(seen) != 3 || !seen[a2.RequestID] || !seen[a3.RequestID] {
		t.Fatalf("paging must cover all 3 cases once: %v", seen)
	}

	sum, err := st.SummariseRegister(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 3 || sum.Open != 2 || sum.Closed != 1 || sum.OpenUnverified != 2 || sum.OpenNoManifest != 2 ||
		sum.ByRightFamily["ACCESS"] != 2 || sum.ClosedByOutcome["FULFILLED"] != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	if sumB, _ := st.SummariseRegister(ctxFor(tenantB), time.Now().UTC()); sumB.Total != 1 {
		t.Fatalf("tenant B summary must count only its own case: %+v", sumB)
	}
}
