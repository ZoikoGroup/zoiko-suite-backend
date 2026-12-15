package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type boFixture struct {
	*shareFixture
	pool *pgxpool.Pool
}

func newBOFixture(t *testing.T) (*boFixture, context.Context) {
	t.Helper()
	pool := openSharePool(t)
	_, filename, _, _ := runtime.Caller(0)
	_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS beneficial_owner_declarations CASCADE; DROP FUNCTION IF EXISTS beneficial_owner_append_only();`)
	sql, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "../../deployments/migrations/000006_beneficial_owners.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), string(sql)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 1000, VotingRights: true, CreatedBy: "secretary"}
	if err := s.CreateShareClass(ctx, c); err != nil {
		t.Fatal(err)
	}
	return &boFixture{shareFixture: &shareFixture{s: s, ctx: ctx, class: c}, pool: pool}, ctx
}

func pct(v float64) *float64 { return &v }

func declare(t *testing.T, s store.BeneficialOwnerStore, ctx context.Context, holder string, p float64) *domain.BeneficialOwner {
	t.Helper()
	b := &domain.BeneficialOwner{LegalEntityID: "le-1", OwnerType: domain.OwnerPerson, OwnerName: "Owner " + holder,
		SourceHolderID: holder, OwnershipPercentage: pct(p), ControlType: domain.ControlShares, DeclaredBy: "secretary"}
	if err := s.DeclareBeneficialOwner(ctx, b); err != nil {
		t.Fatalf("declare: %v", err)
	}
	return b
}

func TestBeneficialOwner_DeclareConfirmCease(t *testing.T) {
	f, ctx := newBOFixture(t)
	b := declare(t, f.s, ctx, "alice", 60)
	if b.Status != domain.BODeclared || b.SanctionsScreeningStatus != "NOT_CONNECTED" {
		t.Fatalf("a new declaration is DECLARED with screening NOT_CONNECTED: %+v", b)
	}
	if _, err := f.s.ConfirmBeneficialOwner(ctx, b.UboID, "approver", ""); !errors.Is(err, domain.ErrBeneficialOwnerEvidence) {
		t.Fatalf("confirming without evidence must be refused, got %v", err)
	}
	if _, err := f.s.ConfirmBeneficialOwner(ctx, b.UboID, "secretary", "doc-1"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("the declarer may not confirm their own declaration, got %v", err)
	}
	c, err := f.s.ConfirmBeneficialOwner(ctx, b.UboID, "approver", "doc-1")
	if err != nil || c.Status != domain.BOConfirmed || c.EvidenceRef != "doc-1" || c.ConfirmedBy != "approver" {
		t.Fatalf("confirm: %+v %v", c, err)
	}
	if _, err := f.s.ConfirmBeneficialOwner(ctx, b.UboID, "approver2", "doc-1"); !errors.Is(err, domain.ErrBeneficialOwnerStatus) {
		t.Fatalf("a confirmed declaration cannot be confirmed again, got %v", err)
	}
	z, err := f.s.CeaseBeneficialOwner(ctx, b.UboID, "approver", "2026-12-01", "sold down")
	if err != nil || z.Status != domain.BOCeased || z.CeasedOn != "2026-12-01" {
		t.Fatalf("cease: %+v %v", z, err)
	}
	if _, err := f.s.CeaseBeneficialOwner(ctx, b.UboID, "approver", "2026-12-02", "again"); !errors.Is(err, domain.ErrBeneficialOwnerStatus) {
		t.Fatalf("a ceased declaration is final, got %v", err)
	}
}

func TestBeneficialOwner_FactsAreImmutableAndScreeningCannotBeSet(t *testing.T) {
	f, ctx := newBOFixture(t)
	b := declare(t, f.s, ctx, "alice", 60)
	pool := f.pool
	for name, q := range map[string]string{
		"edit the percentage":      `UPDATE beneficial_owner_declarations SET ownership_percentage = 5 WHERE ubo_id = $1`,
		"edit the owner":           `UPDATE beneficial_owner_declarations SET owner_name = 'Someone else' WHERE ubo_id = $1`,
		"delete":                   `DELETE FROM beneficial_owner_declarations WHERE ubo_id = $1`,
		"claim screening":          `UPDATE beneficial_owner_declarations SET sanctions_screening_status = 'CLEAR' WHERE ubo_id = $1`,
		"confirm without evidence": `UPDATE beneficial_owner_declarations SET status = 'CONFIRMED' WHERE ubo_id = $1`,
	} {
		if _, err := pool.Exec(context.Background(), q, b.UboID); err == nil {
			t.Errorf("%s must be refused by the database", name)
		}
	}
}

func TestBeneficialOwner_ReviewUsesTheLedgerAndStatesItsLimits(t *testing.T) {
	f, ctx := newBOFixture(t)
	f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	f.run(t, domain.ShareTxnIssue, 300, "", "bob", "2026-01-10")
	f.run(t, domain.ShareTxnIssue, 100, "", "carol", "2026-01-10")
	declare(t, f.s, ctx, "alice", 60)

	rev, err := f.s.ReviewBeneficialOwners(ctx, "le-1", "2026-12-15", 25)
	if err != nil {
		t.Fatal(err)
	}
	var undeclared, unconfirmed int
	for _, x := range rev.Findings {
		switch x.Code {
		case domain.FindingUndeclaredOverThreshold:
			undeclared++
			if x.HolderID != "bob" {
				t.Errorf("only bob is over the threshold and undeclared, got %s", x.HolderID)
			}
		case domain.FindingUnconfirmed:
			unconfirmed++
		}
	}
	if undeclared != 1 || unconfirmed != 1 {
		t.Fatalf("want bob flagged and alice unconfirmed: %+v", rev.Findings)
	}
	if rev.ChainTracing != "NOT_PERFORMED" || rev.SanctionsScreening != "NOT_CONNECTED" {
		t.Fatalf("limits not stated: %+v", rev)
	}
}

func TestBeneficialOwner_TenantIsolation(t *testing.T) {
	f, ctx := newBOFixture(t)
	b := declare(t, f.s, ctx, "alice", 60)
	other := tenantCtx("tenant-b")
	if _, err := f.s.GetBeneficialOwner(other, b.UboID); !errors.Is(err, domain.ErrBeneficialOwnerNotFound) {
		t.Fatalf("another tenant must not see it, got %v", err)
	}
	if list, _ := f.s.ListBeneficialOwners(other, "le-1", ""); len(list) != 0 {
		t.Fatalf("another tenant listed %d declarations", len(list))
	}
}
