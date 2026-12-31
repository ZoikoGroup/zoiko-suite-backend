package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).

func enforcedContract(createdBy string) *domain.Contract {
	c := newContract("le-us", createdBy)
	c.Jurisdiction = "GB"
	c.JurisdictionProfile = domain.JurisdictionProfile{
		JurisdictionGate: domain.JurisdictionGateEnforced, JurisdictionReview: domain.JurisdictionNotChecked, Provenance: domain.ProvenanceNative,
		ForumJurisdiction: "DE", IncorporationJurisdiction: "US-DE", PerformanceLocation: "FR",
		RegulatoryRegimes: []string{"GDPR", "DORA"},
	}
	return c
}

func blockCode(t *testing.T, err error) string {
	t.Helper()
	var b *domain.JurisdictionBlock
	if !errors.As(err, &b) {
		t.Fatalf("want *domain.JurisdictionBlock, got %v", err)
	}
	return b.Code
}

func TestJurisdictionProfile_SeparateFieldsPersistAndUpdate(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}

	c := enforcedContract("drafter-1")
	c.JurisdictionProfile.UnresolvedJurisdictionRef = ""
	if err := s.CreateContract(ctx, c, au); err != nil {
		t.Fatal(err)
	}
	p, err := s.LoadJurisdictionProfile(ctx, c.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	if p.ForumJurisdiction != "DE" || p.IncorporationJurisdiction != "US-DE" || p.PerformanceLocation != "FR" ||
		len(p.RegulatoryRegimes) != 2 || p.JurisdictionGate != "ENFORCED" || p.JurisdictionReview != "NOT_CHECKED" || p.Provenance != "NATIVE" {
		t.Fatalf("profile not persisted as given: %+v", p)
	}
	got, _ := s.GetContract(ctx, c.ContractID)
	if got.Jurisdiction != "GB" {
		t.Fatalf("governing law column changed: %q", got.Jurisdiction)
	}

	// Update: the separate fields change independently of the governing law.
	got.JurisdictionProfile = *p
	got.JurisdictionProfile.ForumJurisdiction = "NL"
	got.JurisdictionProfile.UnresolvedJurisdictionRef = "arbitration seat to be agreed"
	if err := s.UpdateContract(ctx, got, "forum", au); err != nil {
		t.Fatal(err)
	}
	p, _ = s.LoadJurisdictionProfile(ctx, c.ContractID)
	g2, _ := s.GetContract(ctx, c.ContractID)
	if p.ForumJurisdiction != "NL" || p.IncorporationJurisdiction != "US-DE" || p.UnresolvedJurisdictionRef != "arbitration seat to be agreed" || g2.Jurisdiction != "GB" {
		t.Fatalf("update: %+v governing=%q", p, g2.Jurisdiction)
	}
}

func TestJurisdictionProfile_LegacyContractReadsNotCheckedAndKeepsWorking(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	// A contract with no profile row is what migration 000028 leaves every existing contract as.
	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.LoadJurisdictionProfile(ctx, c.ContractID)
	if err != nil || p.JurisdictionReview != "NOT_CHECKED" || p.JurisdictionGate != "LEGACY" || p.Provenance != "NATIVE" {
		t.Fatalf("legacy profile: %+v %v", p, err)
	}
	if n, err := execTenant(pool, "tenant-a", `SELECT 1 FROM contract_jurisdiction_profiles WHERE contract_id=$1`, c.ContractID); err != nil || n != 0 {
		t.Fatalf("a legacy contract must have no profile row: n=%d err=%v", n, err)
	}
	// It still runs the whole lifecycle (TestPgStore_FullLifecycle_ReachesEffective covers it end to end); here send must pass.
	au := store.Audit{ActorID: "lead-1"}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec", au); err != nil {
		t.Fatalf("legacy approve: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, au); err != nil {
		t.Fatalf("legacy send must keep working: %v", err)
	}
	// It is still reported NOT_CHECKED, never certified.
	if p, _ = s.LoadJurisdictionProfile(ctx, c.ContractID); p.JurisdictionReview != "NOT_CHECKED" {
		t.Fatalf("legacy contract became %s", p.JurisdictionReview)
	}
}

func TestJurisdictionProfile_ProtectedTransitionsBlockedUntilCertified(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	drafter, lead := store.Audit{ActorID: "drafter-1"}, store.Audit{ActorID: "lead-1"}

	// A policy that requires a JURISDICTION review for every contract.
	if _, err := s.CreateReviewPolicy(ctx, domain.CreateReviewPolicyRequest{ReviewKind: "JURISDICTION"}, lead); err != nil {
		t.Fatalf("policy: %v", err)
	}
	c := enforcedContract("drafter-1")
	if err := s.CreateContract(ctx, c, drafter); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, drafter); err != nil {
		t.Fatal(err)
	}

	// Approval: blocked while policy requires jurisdiction and none is certified.
	_, err := s.ApproveContract(ctx, c.ContractID, "dec-1", lead)
	if code := blockCode(t, err); code != domain.CodeJurisdictionReviewRequired {
		t.Fatalf("approve code %q", code)
	}

	// An UNCERTIFIED review (requested, then CHANGES_REQUIRED) does not certify.
	rv, err := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "JURISDICTION"}, drafter)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "CHANGES_REQUIRED", Note: "wrong forum"}, lead); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.LoadJurisdictionProfile(ctx, c.ContractID); p.JurisdictionReview != "NOT_CHECKED" {
		t.Fatalf("CHANGES_REQUIRED certified the contract: %+v", p)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-1", lead); blockCode(t, err) != domain.CodeJurisdictionReviewRequired {
		t.Fatalf("approve after rejected review: %v", err)
	}

	// The requester cannot certify their own review.
	rv2, err := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "JURISDICTION"}, drafter)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideReview(ctx, c.ContractID, rv2.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "self"}, drafter); !errors.Is(err, domain.ErrReviewSelfDecision) {
		t.Fatalf("self-certification: %v", err)
	}
	if _, err := s.DecideReview(ctx, c.ContractID, rv2.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "law, form and applicability reviewed"}, lead); err != nil {
		t.Fatal(err)
	}
	p, _ := s.LoadJurisdictionProfile(ctx, c.ContractID)
	if p.JurisdictionReview != "CERTIFIED" || p.JurisdictionCertifiedBy == nil || *p.JurisdictionCertifiedBy != "lead-1" {
		t.Fatalf("not certified: %+v", p)
	}
	// Separate fields survive certification untouched.
	if p.ForumJurisdiction != "DE" || len(p.RegulatoryRegimes) != 2 {
		t.Fatalf("certification disturbed the fields: %+v", p)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-1", lead); err != nil {
		t.Fatalf("approve once certified: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, lead); err != nil {
		t.Fatalf("send once certified: %v", err)
	}
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x"}, lead); err != nil {
		t.Fatalf("execute once certified: %v", err)
	}
}

func TestJurisdictionProfile_SendAndExecuteBlockedWithoutCertification(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	drafter, lead := store.Audit{ActorID: "drafter-1"}, store.Audit{ActorID: "lead-1"}

	c := enforcedContract("drafter-1")
	if err := s.CreateContract(ctx, c, drafter); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SubmitReview(ctx, c.ContractID, drafter)
	// No policy: approval is not blocked by jurisdiction.
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-1", lead); err != nil {
		t.Fatalf("approve without policy: %v", err)
	}
	_, err := s.SendForSignature(ctx, c.ContractID, lead)
	if code := blockCode(t, err); code != domain.CodeJurisdictionNotCertified {
		t.Fatalf("send code %q", code)
	}
	// Execution is blocked on its own, even if the signature state was forced to SENT out of band.
	if n, err := execTenant(pool, "tenant-a", `UPDATE contracts SET signature_status='SENT' WHERE contract_id=$1`, c.ContractID); err != nil || n != 1 {
		t.Fatalf("cannot force signature state: n=%d err=%v", n, err)
	}
	_, err = s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x"}, lead)
	if code := blockCode(t, err); code != domain.CodeJurisdictionNotCertified {
		t.Fatalf("execute code %q", code)
	}
	got, _ := s.GetContract(ctx, c.ContractID)
	if got.Status != domain.ContractStatusApproved {
		t.Fatalf("a blocked execution changed the contract: %s", got.Status)
	}
}

func TestJurisdictionProfile_EditResetsCertification(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	drafter, lead := store.Audit{ActorID: "drafter-1"}, store.Audit{ActorID: "lead-1"}

	c := enforcedContract("drafter-1")
	if err := s.CreateContract(ctx, c, drafter); err != nil {
		t.Fatal(err)
	}
	rv, _ := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "JURISDICTION"}, drafter)
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "ok"}, lead); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.LoadJurisdictionProfile(ctx, c.ContractID); p.JurisdictionReview != "CERTIFIED" {
		t.Fatalf("setup: %+v", p)
	}
	got, _ := s.GetContract(ctx, c.ContractID)
	got.Title = "changed after certification"
	if err := s.UpdateContract(ctx, got, "edit", drafter); err != nil {
		t.Fatal(err)
	}
	p, _ := s.LoadJurisdictionProfile(ctx, c.ContractID)
	if p.JurisdictionReview != "NOT_CHECKED" || p.JurisdictionCertifiedBy != nil {
		t.Fatalf("an edit left the old certification standing: %+v", p)
	}
	// A review decided against an older version cannot certify the new one.
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "again"}, lead); err == nil {
		t.Fatal("a decided review was decided twice")
	}
}

func TestJurisdictionProfile_ImportedInstrumentIsNeverActivatedAsVerified(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	drafter, lead := store.Audit{ActorID: "drafter-1"}, store.Audit{ActorID: "lead-1"}

	c := enforcedContract("drafter-1")
	c.JurisdictionProfile.Provenance = domain.ProvenanceImportedUnverified
	c.JurisdictionProfile.ImportSourceReference = "scanned original, 2019"
	if err := s.CreateContract(ctx, c, drafter); err != nil {
		t.Fatal(err)
	}
	// Even a certified jurisdiction review does not make it activatable.
	rv, _ := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "JURISDICTION"}, drafter)
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "ok"}, lead); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SubmitReview(ctx, c.ContractID, drafter)
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-1", lead); blockCode(t, err) != domain.CodeUnverifiedImport {
		t.Fatalf("approve of an import: %v", err)
	}
	// Provenance is fixed once recorded.
	if _, err := execTenant(pool, "tenant-a", `UPDATE contract_jurisdiction_profiles SET provenance='NATIVE' WHERE contract_id=$1`, c.ContractID); err == nil {
		t.Fatal("provenance of an import was rewritten to NATIVE")
	}
	if _, err := execTenant(pool, "tenant-a", `DELETE FROM contract_jurisdiction_profiles WHERE contract_id=$1`, c.ContractID); err == nil {
		t.Fatal("a profile row was deleted")
	}
}

func TestJurisdictionProfile_TenantIsolation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	a, b := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	c := enforcedContract("drafter-1")
	if err := s.CreateContract(a, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.LoadJurisdictionProfile(b, c.ContractID)
	if err != nil || p.JurisdictionGate != "LEGACY" || p.ForumJurisdiction != "" {
		t.Fatalf("another tenant saw the profile: %+v %v", p, err)
	}
}

// execTenant runs one statement under the tenant's RLS scope and returns the rows it touched (or, for a SELECT, the
// rows it returned). The error is the statement's, so a trigger refusal is visible.
func execTenant(pool *pgxpool.Pool, tenant, sql string, args ...interface{}) (int64, error) {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		return 0, err
	}
	if strings.HasPrefix(strings.TrimSpace(sql), "SELECT") {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var n int64
		for rows.Next() {
			n++
		}
		return n, rows.Err()
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	n := tag.RowsAffected()
	return n, tx.Commit(ctx)
}

// CONTRACT_IMPORT quarantine: scan_status is persisted, defaults to NOT_SCANNED for an import that names none, is
// absent for a native contract, and the schema refuses a combination that would read an import as not applicable.
func TestJurisdictionProfile_ImportScanStatusPersistsAndIsConstrained(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}

	imp := enforcedContract("drafter-1")
	imp.JurisdictionProfile.Provenance = domain.ProvenanceImportedUnverified
	imp.JurisdictionProfile.ImportSourceReference = "scanned original, 2019"
	imp.JurisdictionProfile.ScanStatus = domain.ScanNotConfigured
	if err := s.CreateContract(ctx, imp, au); err != nil {
		t.Fatal(err)
	}
	if p, err := s.LoadJurisdictionProfile(ctx, imp.ContractID); err != nil || p.ScanStatus != domain.ScanNotConfigured || p.Provenance != domain.ProvenanceImportedUnverified {
		t.Fatalf("import profile: %+v %v", p, err)
	}
	unset := enforcedContract("drafter-1")
	unset.JurisdictionProfile.Provenance = domain.ProvenanceImportedUnverified
	unset.JurisdictionProfile.ImportSourceReference = "scanned original, 2020"
	if err := s.CreateContract(ctx, unset, au); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.LoadJurisdictionProfile(ctx, unset.ContractID); p.ScanStatus != domain.ScanNotScanned {
		t.Fatalf("an import naming no scan status must read NOT_SCANNED, got %q", p.ScanStatus)
	}
	native := enforcedContract("drafter-1")
	if err := s.CreateContract(ctx, native, au); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.LoadJurisdictionProfile(ctx, native.ContractID); p.ScanStatus != "" {
		t.Fatalf("a native contract carries no scan status, got %q", p.ScanStatus)
	}
	// The schema refuses a native row with a scan status and an import marked NOT_APPLICABLE or unknown.
	for name, q := range map[string]string{
		"native with scan status":   `UPDATE contract_jurisdiction_profiles SET scan_status='CLEAN' WHERE contract_id=$1`,
		"import not applicable":     `UPDATE contract_jurisdiction_profiles SET scan_status='NOT_APPLICABLE' WHERE contract_id=$1`,
		"import with unknown value": `UPDATE contract_jurisdiction_profiles SET scan_status='VERIFIED' WHERE contract_id=$1`,
	} {
		id := imp.ContractID
		if name == "native with scan status" {
			id = native.ContractID
		}
		if _, err := execTenant(pool, "tenant-a", q, id); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	// A recorded CLEAN does not verify anything: the import is still refused for every protected action.
	if _, err := execTenant(pool, "tenant-a", `UPDATE contract_jurisdiction_profiles SET scan_status='CLEAN' WHERE contract_id=$1`, imp.ContractID); err != nil {
		t.Fatal(err)
	}
	lead := store.Audit{ActorID: "lead-1"}
	rv, _ := s.RequestReview(ctx, imp.ContractID, domain.RequestReviewRequest{ReviewKind: "JURISDICTION"}, au)
	if _, err := s.DecideReview(ctx, imp.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "ok"}, lead); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SubmitReview(ctx, imp.ContractID, au)
	if _, err := s.ApproveContract(ctx, imp.ContractID, "dec-2", lead); blockCode(t, err) != domain.CodeUnverifiedImport {
		t.Fatalf("approve of a CLEAN-scanned import: %v", err)
	}
}
