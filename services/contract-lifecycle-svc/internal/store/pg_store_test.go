package store_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// openTestPool connects to a real Postgres and reapplies the migrations from
// a clean slate. Skips (not fails) if TEST_DATABASE_URL isn't set — same
// convention as every other service in this platform.
func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	requireThrowawayDatabase(t, dsn)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to connect to postgres: %v", err)
	}
	t.Cleanup(pool.Close)
	lastTestPool = pool

	_, filename, _, _ := runtime.Caller(0)
	base := filepath.Dir(filename)

	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS signing_authority_profiles, contract_execution_records, contract_execution_reviews, contract_execution_submissions, execution_policies, contract_jurisdiction_profiles, contract_reference_checks, contract_renewal_notices, legal_matter_workstream_history, legal_matter_workstream_notes, legal_matter_workstreams, legal_matter_spend_links, legal_matter_parties, contract_clauses, contract_reviews, contract_review_policies, contract_novations, contract_parties, contract_approval_trail, ip_backfill_marks, ip_encumbrances, ip_asset_territories, ip_asset_classes, ip_ownership, ip_lead_profiles, legal_matter_access, ip_asset_fees, ip_events, ip_evidence, ip_licences, ip_asset_deadlines, ip_assets, legal_matter_events, legal_matter_hold_requests, legal_matter_evidence, legal_matter_deadlines, legal_matter_issues, legal_matter_counsel, legal_matters, contract_variations, contract_deviations, contract_versions, contracts, outbox_events, idempotency_keys CASCADE;`)

	// Every forward migration, in order — the same set init-db.sh applies.
	ups, err := filepath.Glob(filepath.Join(base, "../../deployments/migrations", "*.up.sql"))
	if err != nil || len(ups) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(ups)
	for _, m := range ups {
		sql, err := os.ReadFile(m)
		if err != nil {
			t.Fatalf("failed to read migration %s: %v", m, err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("failed to apply migration %s: %v", filepath.Base(m), err)
		}
	}

	return pool
}

func requireThrowawayDatabase(t *testing.T, dsn string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("refusing to run: TEST_DATABASE_URL is not a parseable URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.Contains(strings.ToLower(dbName), "test") {
		t.Fatalf("refusing to run: TEST_DATABASE_URL names database %q, which is not recognisably "+
			"disposable, and this suite DROPs contracts and contract_versions.", dbName)
	}
}

func tenantCtx(tenantID string) context.Context {
	return middleware.WithTenant(context.Background(), tenantID)
}

func newContract(legalEntityID, createdBy string) *domain.Contract {
	return &domain.Contract{
		LegalEntityID:    legalEntityID,
		ContractType:     domain.ContractTypeVendor,
		Title:            "Cloud Services Agreement",
		CounterpartyID:   "cp-001",
		CounterpartyName: "Acme Cloud",
		EffectiveFrom:    "2026-01-01",
		Currency:         "USD",
		TotalValue:       50000,
		CreatedBy:        createdBy,
	}
}

// The full happy path: a contract must pass through every orthogonal
// dimension transition to reach EFFECTIVE, and each command's own
// attribution is recorded distinctly.
func TestPgStore_FullLifecycle_ReachesEffective(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if c.Status != domain.ContractStatusDraft || c.SignatureStatus != domain.SignatureStatusNotRequested {
		t.Fatalf("new contract status = %s/%s, want DRAFT/NOT_REQUESTED", c.Status, c.SignatureStatus)
	}

	reviewed, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"})
	if err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if reviewed.Status != domain.ContractStatusReview {
		t.Fatalf("status after submit = %s, want REVIEW", reviewed.Status)
	}

	approved, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if approved.Status != domain.ContractStatusApproved {
		t.Fatalf("status after approve = %s, want APPROVED", approved.Status)
	}

	sent, err := s.SendForSignature(ctx, c.ContractID, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("send for signature: %v", err)
	}
	if sent.SignatureStatus != domain.SignatureStatusSent {
		t.Fatalf("signature_status after send = %s, want SENT", sent.SignatureStatus)
	}
	if sent.Status != domain.ContractStatusApproved {
		t.Fatalf("lifecycle status changed by SendForSignature: %s, want still APPROVED (orthogonal dimensions)", sent.Status)
	}

	allowExec(t, ctx, c)
	executed, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "counterparty-signer"}, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("record execution: %v", err)
	}
	if executed.Status != domain.ContractStatusEffective {
		t.Fatalf("status after execution = %s, want EFFECTIVE", executed.Status)
	}
	if executed.SignatureStatus != domain.SignatureStatusCompleted {
		t.Fatalf("signature_status after execution = %s, want COMPLETED", executed.SignatureStatus)
	}
}

// An approved-for-signature version is immutable (LEG-05 §7.1): CreateVersion
// (UpdateContract) must refuse once the contract has left DRAFT/REVIEW.
func TestPgStore_UpdateContract_RefusedOnceApproved(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}

	c.Title = "Materially different terms"
	if err := s.UpdateContract(ctx, c, "sneaking in a change", store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrWrongLifecycleStatus) {
		t.Fatalf("update after APPROVED returned %v, want ErrWrongLifecycleStatus", err)
	}
}

// Segregation of duties is re-checked against the locked row.
func TestPgStore_ApproveContract_SelfApprovalIsRefusedAtTheWrite(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self-approve returned %v, want ErrSelfApprovalNotAllowed", err)
	}
}

// RecordExecution before SendForSignature is refused.
func TestPgStore_RecordExecution_RefusedWithoutSignatureSent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x"}, store.Audit{ActorID: "legal-lead-1"}); !errors.Is(err, domain.ErrSignatureNotSent) {
		t.Fatalf("record execution without signature sent returned %v, want ErrSignatureNotSent", err)
	}
}

// Amend and Renew keep the contract EFFECTIVE while recording a new version
// — neither is a status value (see migration 000003's doc comment).
func TestPgStore_AmendAndRenew_StayEffective(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("send for signature: %v", err)
	}
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "counterparty-signer"}, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("record execution: %v", err)
	}

	amended, err := s.AmendContract(ctx, c.ContractID, &domain.AmendContractRequest{TotalValue: 75000, ChangeSummary: "scope increase"}, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("amend: %v", err)
	}
	if amended.Status != domain.ContractStatusEffective {
		t.Fatalf("status after amend = %s, want still EFFECTIVE", amended.Status)
	}
	if amended.TotalValue != 75000 {
		t.Fatalf("total_value after amend = %v, want 75000", amended.TotalValue)
	}

	renewed, err := s.RenewContract(ctx, c.ContractID, &domain.RenewContractRequest{NewEffectiveTo: "2027-01-01"}, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.Status != domain.ContractStatusEffective {
		t.Fatalf("status after renew = %s, want still EFFECTIVE", renewed.Status)
	}
	if renewed.EffectiveTo == nil || *renewed.EffectiveTo != "2027-01-01" {
		t.Fatalf("effective_to after renew = %v, want 2027-01-01", renewed.EffectiveTo)
	}

	versions, err := s.ListContractVersions(ctx, c.ContractID)
	if err != nil {
		t.Fatalf("list versions: %v", err)
	}
	// Initial draft, approved, executed, amended, renewed = 5 snapshots.
	if len(versions) != 5 {
		t.Fatalf("expected 5 version snapshots, got %d", len(versions))
	}
}

// A DRAFT or REVIEW contract has nothing to terminate.
func TestPgStore_TerminateContract_RefusedBeforeApproved(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.TerminateContract(ctx, c.ContractID, &domain.TerminateContractRequest{TerminationNote: "n/a"}, store.Audit{ActorID: "x"}); !errors.Is(err, domain.ErrWrongLifecycleStatus) {
		t.Fatalf("terminate a DRAFT contract returned %v, want ErrWrongLifecycleStatus", err)
	}
}

// A write must not be able to conclude another tenant's contract, and the
// policy must actually apply — FORCE ROW LEVEL SECURITY, added in migration
// 000003, is what makes that true for this superuser connection.
func TestPgStore_Transitions_AreTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(tenantCtx("tenant-a"), c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := s.SubmitReview(tenantCtx("tenant-b"), c.ContractID, store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant submit returned %v, want ErrContractNotFound", err)
	}
	if _, err := s.GetContract(tenantCtx("tenant-b"), c.ContractID); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant read returned %v, want ErrContractNotFound", err)
	}
}

// approvedAndSent drives a new contract to APPROVED with signature SENT, the
// state in which the execution gate is judged.
func approvedAndSent(t *testing.T, s *store.PgStore, ctx context.Context, entity string) *domain.Contract {
	t.Helper()
	c := newContract(entity, "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit review: %v", err)
	}
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-001", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("send for signature: %v", err)
	}
	return c
}

func raiseDeviation(t *testing.T, s *store.PgStore, ctx context.Context, contractID, by string) *domain.Deviation {
	t.Helper()
	d := &domain.Deviation{ContractID: contractID, Description: "Uncapped liability", RiskLevel: domain.DeviationRiskHigh}
	if err := s.CreateDeviation(ctx, d, store.Audit{ActorID: by}); err != nil {
		t.Fatalf("raise deviation: %v", err)
	}
	return d
}

// An open deviation stops RecordExecution at the write, under the row lock —
// the check that cannot be raced, whatever the handler saw.
func TestPgStore_RecordExecution_RefusedWhileADeviationIsOpen(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := approvedAndSent(t, s, ctx, "le-us")
	d := raiseDeviation(t, s, ctx, c.ContractID, "drafter-1")

	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x", SignatoryPrincipalID: "signer-1"}, store.Audit{ActorID: "legal-lead-1"}); !errors.Is(err, domain.ErrDeviationsUncleared) {
		t.Fatalf("execution with an open deviation returned %v, want ErrDeviationsUncleared", err)
	}
	if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, domain.DeviationDecisionClear, "accepted", store.Audit{ActorID: "counsel-2"}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	executed, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x", SignatoryPrincipalID: "signer-1"}, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("execution after clearing: %v", err)
	}
	if executed.Status != domain.ContractStatusEffective {
		t.Fatalf("status = %s, want EFFECTIVE", executed.Status)
	}
	versions, _ := s.ListContractVersions(ctx, c.ContractID)
	last := versions[len(versions)-1]
	if !strings.Contains(last.ChangeSummary, "signer-1") {
		t.Errorf("version summary %q does not name the validated signatory", last.ChangeSummary)
	}
}

func TestPgStore_Deviation_RaiserCannotClearOrReject_AtTheWrite(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := approvedAndSent(t, s, ctx, "le-us")
	d := raiseDeviation(t, s, ctx, c.ContractID, "drafter-1")

	for _, decision := range []domain.DeviationDecision{domain.DeviationDecisionClear, domain.DeviationDecisionReject} {
		if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, decision, "", store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrDeviationSelfDecision) {
			t.Fatalf("%s by the raiser returned %v, want ErrDeviationSelfDecision", decision, err)
		}
	}
}

func TestPgStore_Deviation_RejectedBlocksUntilWithdrawnByRaiser(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := approvedAndSent(t, s, ctx, "le-us")
	d := raiseDeviation(t, s, ctx, c.ContractID, "drafter-1")

	if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, domain.DeviationDecisionReject, "no", store.Audit{ActorID: "counsel-2"}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	allowExec(t, ctx, c)
	req := &domain.RecordExecutionRequest{SignedBy: "x", SignatoryPrincipalID: "signer-1"}
	if _, err := s.RecordExecution(ctx, c.ContractID, req, store.Audit{ActorID: "legal-lead-1"}); !errors.Is(err, domain.ErrDeviationsUncleared) {
		t.Fatalf("a rejected deviation must keep blocking, got %v", err)
	}
	if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, domain.DeviationDecisionWithdraw, "", store.Audit{ActorID: "counsel-2"}); !errors.Is(err, domain.ErrDeviationWithdrawNotRaiser) {
		t.Fatalf("withdraw by a non-raiser returned %v, want ErrDeviationWithdrawNotRaiser", err)
	}
	if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, domain.DeviationDecisionWithdraw, "fixed", store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("withdraw by the raiser: %v", err)
	}
	if _, err := s.RecordExecution(ctx, c.ContractID, req, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("execution after withdrawal: %v", err)
	}
	// A decided deviation cannot be decided again.
	if _, err := s.DecideDeviation(ctx, c.ContractID, d.DeviationID, domain.DeviationDecisionClear, "", store.Audit{ActorID: "counsel-3"}); !errors.Is(err, domain.ErrDeviationNotDecidable) {
		t.Fatalf("re-deciding a withdrawn deviation returned %v, want ErrDeviationNotDecidable", err)
	}
}

func TestPgStore_Deviation_CannotBeRaisedAgainstAnExecutedContract(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := approvedAndSent(t, s, ctx, "le-us")
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "x", SignatoryPrincipalID: "signer-1"}, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	d := &domain.Deviation{ContractID: c.ContractID, Description: "late", RiskLevel: domain.DeviationRiskLow}
	if err := s.CreateDeviation(ctx, d, store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrDeviationContractStatus) {
		t.Fatalf("raising against an EFFECTIVE contract returned %v, want ErrDeviationContractStatus", err)
	}
}

func TestPgStore_Deviations_AreTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	c := approvedAndSent(t, s, tenantCtx("tenant-a"), "le-us")
	d := raiseDeviation(t, s, tenantCtx("tenant-a"), c.ContractID, "drafter-1")

	if _, err := s.DecideDeviation(tenantCtx("tenant-b"), c.ContractID, d.DeviationID, domain.DeviationDecisionClear, "", store.Audit{ActorID: "counsel-2"}); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant decision returned %v, want ErrContractNotFound", err)
	}
	if devs, err := s.ListDeviations(tenantCtx("tenant-b"), c.ContractID); err != nil || len(devs) != 0 {
		t.Fatalf("cross-tenant list returned %v, %v; want nothing", devs, err)
	}
	if devs, err := s.ListDeviations(tenantCtx("tenant-a"), c.ContractID); err != nil || len(devs) != 1 {
		t.Fatalf("owner list returned %v, %v; want one", devs, err)
	}
}
