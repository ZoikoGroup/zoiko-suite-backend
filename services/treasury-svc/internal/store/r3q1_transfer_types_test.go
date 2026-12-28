//go:build integration

package store_test

// CTO directive ZS-FIN-CTO-003 Q1/Q2 (migration 000032): transfer types are OFF until a legal entity's enablement is
// approved by someone other than its proposer; approval of a transfer needs its type enabled for its entities and
// records the enablements; the database holds the rules.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

func r3Propose(t *testing.T, ctx context.Context, tenantID, entity, typ, by, key string) (*domain.TransferTypeEnablement, bool, error) {
	t.Helper()
	p, err := domain.ProposeTypeEnablementParams{TenantID: tenantID, LegalEntityID: entity, TransferType: typ, EvidenceRef: "board-resolution-7",
		Reason: "own-account sweeps", ProposedBy: by, RequestKey: key}.Validate()
	if err != nil {
		return nil, false, err
	}
	return testStore.ProposeTypeEnablement(ctx, p)
}

func r3Enable(t *testing.T, ctx context.Context, tenantID, entity, typ string) *domain.TransferTypeEnablement {
	t.Helper()
	e, _, err := r3Propose(t, ctx, tenantID, entity, typ, "treasurer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	e, err = testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: e.EnablementID, DeciderID: "cfo-1", Approve: true})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func entityOf(t *testing.T, tenantID, account string) string {
	t.Helper()
	var e string
	if err := testPool.QueryRow(context.Background(), `SELECT legal_entity_id FROM bank_accounts WHERE tenant_id = $1 AND bank_account_id::text = $2`, tenantID, account).Scan(&e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestR3Q1_TheRegisterIsMakerCheckedAndVersioned(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)

	e, created, err := r3Propose(t, ctx, tenantID, entity, "sweep", "treasurer-1", "k1")
	if err != nil || !created || e.Status != domain.TypeEnablementPending || e.Version != 1 || e.TransferType != domain.TransferTypeSweep {
		t.Fatalf("propose: %+v %v %v", e, created, err)
	}
	if again, created, err := r3Propose(t, ctx, tenantID, entity, "SWEEP", "treasurer-1", "k1"); err != nil || created || again.EnablementID != e.EnablementID {
		t.Fatalf("replay: %+v %v %v", again, created, err)
	}
	if _, _, err := r3Propose(t, ctx, tenantID, entity, "INTERCOMPANY_FUNDING", "treasurer-1", "k1"); !errors.Is(err, domain.ErrTypeEnablementInvalid) {
		t.Fatalf("key reused for another proposal: %v", err)
	}
	if _, _, err := r3Propose(t, ctx, tenantID, entity, "SWEEP", "treasurer-2", "k2"); !errors.Is(err, domain.ErrTypeEnablementPending) {
		t.Fatalf("second pending change: %v", err)
	}
	if _, err := testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: e.EnablementID, DeciderID: "treasurer-1", Approve: true}); !errors.Is(err, domain.ErrTypeEnablementSelfApproval) {
		t.Fatalf("self approval: %v", err)
	}
	v1, err := testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: e.EnablementID, DeciderID: "cfo-1", Approve: true})
	if err != nil || v1.Status != domain.TypeEnablementActive || v1.DecidedBy == nil || *v1.DecidedBy != "cfo-1" {
		t.Fatalf("approve: %+v %v", v1, err)
	}
	if _, err := testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: e.EnablementID, DeciderID: "cfo-2", Approve: true}); !errors.Is(err, domain.ErrTypeEnablementNotPending) {
		t.Fatalf("decide twice: %v", err)
	}
	// A new version replaces the active one.
	v2p, _, _ := r3Propose(t, ctx, tenantID, entity, "SWEEP", "treasurer-1", "k3")
	if v2p.Version != 2 {
		t.Fatalf("version %d", v2p.Version)
	}
	if _, err := testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: v2p.EnablementID, DeciderID: "cfo-1", Approve: true}); err != nil {
		t.Fatal(err)
	}
	list, _ := testStore.ListTypeEnablements(ctx, tenantID, entity)
	if len(list) != 2 || list[0].Version != 2 || list[0].Status != domain.TypeEnablementActive || list[1].Status != domain.TypeEnablementRevoked ||
		!strings.Contains(list[1].RevokeReason, "replaced by version 2") {
		t.Fatalf("list %+v", list)
	}
	// Rejected proposals stay on record; a revoked one cannot be revoked again.
	r, _, _ := r3Propose(t, ctx, tenantID, entity, "INTERCOMPANY_FUNDING", "treasurer-1", "k4")
	if r, err := testStore.DecideTypeEnablement(ctx, domain.DecideTypeEnablementParams{TenantID: tenantID, EnablementID: r.EnablementID, DeciderID: "cfo-1", Note: "no legal clearance"}); err != nil || r.Status != domain.TypeEnablementRejected {
		t.Fatalf("reject: %+v %v", r, err)
	}
	rv, err := testStore.RevokeTypeEnablement(ctx, domain.RevokeTypeEnablementParams{TenantID: tenantID, EnablementID: v2p.EnablementID, RevokedBy: "cfo-1", Reason: "bank mandate withdrawn"})
	if err != nil || rv.Status != domain.TypeEnablementRevoked {
		t.Fatalf("revoke: %+v %v", rv, err)
	}
	if _, err := testStore.RevokeTypeEnablement(ctx, domain.RevokeTypeEnablementParams{TenantID: tenantID, EnablementID: v2p.EnablementID, RevokedBy: "cfo-1", Reason: "again"}); !errors.Is(err, domain.ErrTypeEnablementNotActive) {
		t.Fatalf("revoke twice: %v", err)
	}
	if _, err := testStore.RevokeTypeEnablement(ctx, domain.RevokeTypeEnablementParams{TenantID: tenantID, EnablementID: uuid.NewString(), RevokedBy: "cfo-1", Reason: "x"}); !errors.Is(err, domain.ErrTypeEnablementNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
}

// Approval needs the type, fitting the accounts, enabled for the paying entity (and the receiving entity for
// INTERCOMPANY_FUNDING); it records the enablements. Revoking one after approval is visible to the release check.
func TestR3Q1_ApprovalBindsTheEnabledType(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	srcEntity, tgtEntity := entityOf(t, tenantID, src), entityOf(t, tenantID, tgt)
	create := func(corr, typ string, cross bool) *domain.TreasuryTransfer {
		tr, _, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: typ, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
			TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "10", CurrencyCode: "USD", IsCrossEntity: cross,
			CorrelationID: corr, MakerPrincipalID: "maker-1"})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	approve := func(id string) (*domain.TreasuryTransfer, error) {
		if err := seedFeePolicy(ctx, tenantID, src, "USD", domain.ChargeBearerOur); err != nil {
			t.Fatal(err)
		}
		return testStore.ApproveTreasuryTransfer(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: id, CheckerPrincipalID: "checker-1", Rail: storeTestRail})
	}
	untyped := create("c-untyped", "", false)
	if _, err := approve(untyped.TransferID); !errors.Is(err, domain.ErrTransferTypeRequired) {
		t.Fatalf("untyped: %v", err)
	}
	sweep := create("c-sweep", domain.TransferTypeSweep, false)
	if _, err := approve(sweep.TransferID); !errors.Is(err, domain.ErrTransferTypeNotEnabled) {
		t.Fatalf("not enabled: %v", err)
	}
	if _, err := approve(create("c-mismatch", domain.TransferTypeSweep, true).TransferID); !errors.Is(err, domain.ErrTransferTypeAccountMismatch) {
		t.Fatalf("sweep across entities: %v", err)
	}
	en := r3Enable(t, ctx, tenantID, srcEntity, domain.TransferTypeSweep)
	got, err := approve(sweep.TransferID)
	if err != nil || got.SourceTypeEnablementID != en.EnablementID || got.TargetTypeEnablementID != "" || got.TransferType != domain.TransferTypeSweep {
		t.Fatalf("approved sweep %+v %v", got, err)
	}
	if ok, err := testStore.TransferTypeEnablementsActive(ctx, tenantID, got.SourceTypeEnablementID); !ok || err != nil {
		t.Fatalf("active: %v %v", ok, err)
	}
	if _, err := testStore.RevokeTypeEnablement(ctx, domain.RevokeTypeEnablementParams{TenantID: tenantID, EnablementID: en.EnablementID, RevokedBy: "cfo-1", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := testStore.TransferTypeEnablementsActive(ctx, tenantID, got.SourceTypeEnablementID); ok {
		t.Fatal("a revoked enablement still reads active")
	}
	if ok, _ := testStore.TransferTypeEnablementsActive(ctx, tenantID, "", ""); ok {
		t.Fatal("no enablement reads active")
	}

	// Intercompany funding: both entities.
	ic := create("c-ic", domain.TransferTypeIntercompanyFund, true)
	r3Enable(t, ctx, tenantID, srcEntity, domain.TransferTypeIntercompanyFund)
	if _, err := approve(ic.TransferID); !errors.Is(err, domain.ErrTransferTypeNotEnabled) || !strings.Contains(err.Error(), tgtEntity) {
		t.Fatalf("receiving entity not enabled: %v", err)
	}
	tgtEn := r3Enable(t, ctx, tenantID, tgtEntity, domain.TransferTypeIntercompanyFund)
	got, err = approve(ic.TransferID)
	if err != nil || got.TargetTypeEnablementID != tgtEn.EnablementID || got.SourceTypeEnablementID == "" {
		t.Fatalf("approved funding %+v %v", got, err)
	}
	// The type is bound: v4 hash, verified at release. The same row carrying its type-less (v3) hash is a change the
	// approval never saw.
	if !strings.HasPrefix(got.ProtectedFieldHash, "v5:") || testStore.VerifyTransferSubject(got) != nil {
		t.Fatalf("hash %q", got.ProtectedFieldHash)
	}
	v3 := *got
	v3.ProtectedFieldHash = store.TransferSubjectHashForTest(got.Amount, got.CurrencyCode, got.SourceBankAccountID, got.TargetBankAccountID, got.ValueDate, got.Purpose, "", "")
	if err := testStore.VerifyTransferSubject(&v3); !errors.Is(err, domain.ErrTransferHashMismatch) {
		t.Fatalf("a typed transfer with a v3 hash verified: %v", err)
	}
}

// Raw SQL cannot bend the rules.
func TestR3Q1_TheDatabaseHoldsTheRules(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	srcEntity := entityOf(t, tenantID, src)
	en := r3Enable(t, ctx, tenantID, srcEntity, domain.TransferTypeSweep)
	if err := seedFeePolicy(ctx, tenantID, src, "USD", domain.ChargeBearerOur); err != nil {
		t.Fatal(err)
	}
	var policyID string
	if err := testPool.QueryRow(context.Background(), `SELECT policy_id::text FROM transfer_fee_policies WHERE tenant_id = $1`, tenantID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	fee := ", fee_policy_id = '" + policyID + "', fee_method = 'CAPPED', max_fee = 1, additional_payer_debit = 1, max_payer_debit = 2" +
		", approval_rail_profile_id = 'rp', approval_rail_profile_digest = 'rd'" // TR-15b4b: so each statement reaches its own rule
	untyped, _, _ := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "1", CurrencyCode: "USD", CorrelationID: "u", MakerPrincipalID: "maker-1"})
	typed, _, _ := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "1", CurrencyCode: "USD", CorrelationID: "t", MakerPrincipalID: "maker-1"})
	draft, _, _ := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "1", CurrencyCode: "USD", CorrelationID: "d", MakerPrincipalID: "maker-1", SaveAsDraft: true})
	bg := context.Background()
	eid := "'" + en.EnablementID + "'"
	for name, tc := range map[string]struct{ q, want string }{
		"approve untyped":             {`UPDATE treasury_transfers SET status = 'APPROVED', checker_principal_id = 'c'` + fee + ` WHERE transfer_id = '` + untyped.TransferID + `'`, "an untyped transfer is not approved"},
		"approve without enablement":  {`UPDATE treasury_transfers SET status = 'APPROVED', checker_principal_id = 'c'` + fee + ` WHERE transfer_id = '` + typed.TransferID + `'`, "not enabled for the paying entity"},
		"type changed after drafting": {`UPDATE treasury_transfers SET transfer_type = 'INTERCOMPANY_FUNDING' WHERE transfer_id = '` + typed.TransferID + `'`, "changes only in DRAFT"},
		"enablement outside approval": {`UPDATE treasury_transfers SET source_type_enablement_id = ` + eid + ` WHERE transfer_id = '` + typed.TransferID + `'`, "recorded only at its approval"},
		"unknown type":                {`UPDATE treasury_transfers SET transfer_type = 'LOAN' WHERE transfer_id = '` + draft.TransferID + `'`, "treasury_transfers_type_known"},
		"enable pooling":              {`INSERT INTO transfer_type_enablements (tenant_id, legal_entity_id, transfer_type, version, evidence_ref, reason, request_key, proposed_by) VALUES ('` + tenantID + `', 'e', 'POOLING', 1, 'e', 'r', 'k-pool', 'p')`, "type_enablement_enableable"},
		"start active":                {`INSERT INTO transfer_type_enablements (tenant_id, legal_entity_id, transfer_type, version, evidence_ref, reason, request_key, proposed_by, status, decided_by, decided_at) VALUES ('` + tenantID + `', 'e2', 'SWEEP', 1, 'e', 'r', 'k-act', 'p', 'ACTIVE', 'q', now())`, "starts PENDING_APPROVAL"},
		"rewrite the decision":        {`UPDATE transfer_type_enablements SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x', revoke_reason = 'r', decided_by = 'someone-else' WHERE enablement_id = ` + eid, "decision never changes"},
		"reactivate":                  {`UPDATE transfer_type_enablements SET status = 'PENDING_APPROVAL', decided_by = NULL, decided_at = NULL WHERE enablement_id = ` + eid, "cannot go from ACTIVE to PENDING_APPROVAL"},
		"rewrite evidence":            {`UPDATE transfer_type_enablements SET evidence_ref = 'other' WHERE enablement_id = ` + eid, "proposal never changes"},
		"delete":                      {`DELETE FROM transfer_type_enablements WHERE enablement_id = ` + eid, "never deleted"},
		"revoke without reason":       {`UPDATE transfer_type_enablements SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x' WHERE enablement_id = ` + eid, "type_enablement_revoked"},
	} {
		if _, err := testPool.Exec(bg, tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// The valid raw approval is accepted: the refusals above are the rules.
	if _, err := testPool.Exec(bg, `UPDATE treasury_transfers SET status = 'APPROVED', checker_principal_id = 'c', source_type_enablement_id = `+eid+fee+` WHERE transfer_id = '`+typed.TransferID+`'`); err != nil {
		t.Fatalf("valid approval (control): %v", err)
	}
	// A self-approved proposal cannot be written as decided.
	if _, err := testPool.Exec(bg, `INSERT INTO transfer_type_enablements (tenant_id, legal_entity_id, transfer_type, version, evidence_ref, reason, request_key, proposed_by) VALUES ('`+tenantID+`', 'e3', 'SWEEP', 1, 'e', 'r', 'k-self', 'p')`); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(bg, `UPDATE transfer_type_enablements SET status = 'ACTIVE', decided_by = 'p', decided_at = now() WHERE request_key = 'k-self'`); err == nil || !strings.Contains(err.Error(), "type_enablement_independent") {
		t.Fatalf("self decision: %v", err)
	}
}

// As the application role, another tenant reads no enablement.
func TestR3Q1_TheRegisterIsTenantScoped(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	r3Enable(t, ctx, tenantID, entity, domain.TransferTypeSweep)
	bg := context.Background()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
	} {
		if _, err := testPool.Exec(bg, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testPool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "tr04_app", "tr04"
	appPool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer appPool.Close()
	app := store.New(appPool, zap.NewNop())
	other := uuid.NewString()
	if list, err := app.ListTypeEnablements(svcmiddleware.WithTenant(bg, other), other, entity); err != nil || len(list) != 0 {
		t.Fatalf("other tenant: %+v %v", list, err)
	}
	if list, err := app.ListTypeEnablements(ctx, tenantID, entity); err != nil || len(list) != 1 {
		t.Fatalf("own tenant (control): %+v %v", list, err)
	}
	var n int
	if err := appPool.QueryRow(bg, `SELECT count(*) FROM transfer_type_enablements`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("an unscoped read saw %d (%v)", n, err)
	}
}

// Down is refused once a type or enablement is recorded; without one, down and up apply.
func TestR3Q1_MigrationDownAndUp(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	r3Enable(t, ctx, tenantID, entity, domain.TransferTypeSweep)
	read := func(n string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000032_transfer_types.down.sql"), read("000032_transfer_types.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000032 down refused") {
		t.Fatalf("down with an enablement: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `UPDATE treasury_transfers SET transfer_type = NULL, source_type_enablement_id = NULL, target_type_enablement_id = NULL`,
		`DELETE FROM transfer_type_enablements`, down, up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
	_ = pgx.ErrNoRows
}

// Q3: the store and the database refuse a release by the maker, approver or authorizer, and record the executor.
func TestR3Q3_TheExecutorIsIndependentAndRecorded(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	tr, _, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "1", CurrencyCode: "USD", CorrelationID: "q3", MakerPrincipalID: "maker-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"maker-1", "checker-1"} {
		if _, err := testStore.MarkTransferSubmitted(ctx, tenantID, tr.TransferID, "att", who, storeTestRail); !errors.Is(err, domain.ErrExecutorNotIndependent) {
			t.Fatalf("%s: %v", who, err)
		}
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE treasury_transfers SET status = 'SUBMITTED', payment_attempt_id = 'a', submitted_by_principal_id = 'checker-1' WHERE transfer_id = $1`, tr.TransferID); err == nil || !strings.Contains(err.Error(), "executor is not its maker") {
		t.Fatalf("raw release by the approver: %v", err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE treasury_transfers SET status = 'SUBMITTED', payment_attempt_id = 'a' WHERE transfer_id = $1`, tr.TransferID); err == nil || !strings.Contains(err.Error(), "named executor") {
		t.Fatalf("raw release with no executor: %v", err)
	}
	got, err := testStore.MarkTransferSubmitted(ctx, tenantID, tr.TransferID, "att", "executor-1", storeTestRail)
	if err != nil || got.SubmittedByPrincipalID != "executor-1" {
		t.Fatalf("release: %+v %v", got, err)
	}
}
