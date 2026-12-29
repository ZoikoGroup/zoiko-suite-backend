//go:build integration

package store_test

// Tracker PC-04a (CTO directive ZS-FIN-CTO-003 Q15): from the approved cut-over an ACC-06 EXCEPTION run is reperformed,
// not certified on its explanation. Before the cut-over, and for a MATCHED run, nothing changes.

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/store"
)

func TestPC04a_AnExceptionRunIsNotCertifiedAfterTheCutover(t *testing.T) {
	pool, _, ctx, _ := pc03aStore(t)
	entity := uuid.NewString()
	cutover := time.Now().UTC().Add(-time.Hour)
	after := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"), store.WithExceptionReperformFrom(cutover))
	before := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"), store.WithExceptionReperformFrom(time.Now().UTC().Add(time.Hour)))

	broke := pc04MustStart(t, ctx, after, pc04Run(entity, "", 25, "preparer-1"))
	pc04Resolve(t, ctx, after, broke, "explainer-1")

	// An explained EXCEPTION is not certified (Q15: "Explanation alone is not reperformance")...
	if _, err := after.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationCertified, "explained", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlExceptionNotCertifiable) {
		t.Fatalf("certify after the cut-over: %v", err)
	}
	// ... unless it predates the cut-over: then the earlier rules apply as they did (here, the totals-only diagnostic).
	if _, err := before.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationCertified, "explained", "certifier-1", "certifier-1", "c"); errors.Is(err, domain.ErrControlExceptionNotCertifiable) {
		t.Fatalf("a run before the cut-over was refused for it: %v", err)
	}
	// Rejecting stays possible after the cut-over.
	if got, err := after.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationFailed, "does not hold", "certifier-1", "certifier-1", "c"); err != nil || got.CertificationStatus == nil || *got.CertificationStatus != domain.ControlCertificationFailed {
		t.Fatalf("reject: %+v %v", got, err)
	}
	// A matched run is not an exception: the rule does not touch it.
	other := uuid.NewString()
	matched := pc04MustStart(t, ctx, after, pc04Run(other, "", 0, "preparer-1"))
	if _, err := after.CertifyControlRun(ctx, matched.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); errors.Is(err, domain.ErrControlExceptionNotCertifiable) {
		t.Fatalf("a matched run was refused as an exception: %v", err)
	}
	// Unset, the store behaves as before.
	off := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	third := pc04MustStart(t, ctx, off, pc04Run(uuid.NewString(), "", 25, "preparer-1"))
	pc04Resolve(t, ctx, off, third, "explainer-1")
	if _, err := off.CertifyControlRun(ctx, third.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); errors.Is(err, domain.ErrControlExceptionNotCertifiable) {
		t.Fatalf("with no cut-over set: %v", err)
	}
}
