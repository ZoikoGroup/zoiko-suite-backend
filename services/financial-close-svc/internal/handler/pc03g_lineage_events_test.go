package handler_test

// Tracker PC-03g (ACC-18): the lineage writes that publish a fact receive the caller's X-Correlation-ID, trimmed, and the
// acting principal; a rebuild hands the store what its first scan found and what was still open after it.

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestPC03g_LineageWritesCarryTheCorrelationAndTheActor(t *testing.T) {
	s := newStubStore()
	s.postedJournalRefs = []domain.PostedJournalRef{
		{FromType: "fx_revaluation_run", FromID: "run-1", JournalID: "journal-1"},
		{FromType: "allocation_run", FromID: "run-2", JournalID: "journal-2"},
	}
	r := newRouter(s, &stubAuthZ{}, &stubClients{})

	if rr := pc03bReq(r, "/v1/lineage/verify-path", domain.VerifyTracePathRequest{
		LegalEntityID: "le-1", FromType: "fx_revaluation_run", FromID: "run-1", ToID: "journal-1",
	}, "auditor-1", "pc03g-verify-1", "", " corr-verify "); rr.Code != http.StatusOK {
		t.Fatalf("verify (missing path): %d %s", rr.Code, rr.Body.String())
	}
	if rr := pc03bReq(r, "/v1/lineage/rebuild?legal_entity_id=le-1", struct{}{}, "admin-1", "", "", "corr-rebuild"); rr.Code != http.StatusOK {
		t.Fatalf("rebuild: %d %s", rr.Code, rr.Body.String())
	}
	// The path exists now: a verification that succeeds publishes nothing.
	if rr := pc03bReq(r, "/v1/lineage/verify-path", domain.VerifyTracePathRequest{
		LegalEntityID: "le-1", FromType: "fx_revaluation_run", FromID: "run-1", ToID: "journal-1",
	}, "auditor-1", "pc03g-verify-2", "", "corr-verify-2"); rr.Code != http.StatusOK {
		t.Fatalf("verify (present path): %d %s", rr.Code, rr.Body.String())
	}
	if got := fmt.Sprint(s.lineageEvents); got != "[verification-failed:corr-verify:auditor-1 rebuilt:corr-rebuild:admin-1]" {
		t.Fatalf("lineage events %s", got)
	}
	if len(s.lineageRebuilds) != 1 {
		t.Fatalf("rebuilds %d", len(s.lineageRebuilds))
	}
	res := s.lineageRebuilds[0]
	if len(res.Found) != 2 || len(res.Remaining) != 0 || res.Status != domain.LineageProjectionCurrent || res.CheckedCount != 2 || res.RebuiltAt.IsZero() {
		t.Fatalf("rebuild result %+v", res)
	}
}

func TestPC03g_ARebuildThatCannotRepairReportsTheRemainingGaps(t *testing.T) {
	s := newStubStore()
	s.postedJournalRefs = []domain.PostedJournalRef{{FromType: "fx_revaluation_run", FromID: "run-1", JournalID: "journal-1"}}
	s.recordEdgeErr = errors.New("lineage_edges unavailable")
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	if rr := pc03bReq(r, "/v1/lineage/rebuild?legal_entity_id=le-1", struct{}{}, "admin-1", "", "", ""); rr.Code != http.StatusOK {
		t.Fatalf("rebuild: %d %s", rr.Code, rr.Body.String())
	}
	res := s.lineageRebuilds[0]
	if len(res.Found) != 1 || len(res.Remaining) != 1 || res.Status != domain.LineageProjectionDegraded || res.DegradedReason == nil {
		t.Fatalf("rebuild result %+v", res)
	}
}
