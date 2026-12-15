//go:build integration

package store_test

// BR-13 (migration 000034): expected-version and the durable Idempotency-Key on the single-line commands.
// Attacked through the real store: the version advances only on a real change, a stale If-Match is refused with no
// side effect, a replayed key returns the stored line and does not repeat the command, and a refused command leaves
// the key free.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

func lineVersion(t *testing.T, ctx context.Context, id string) int64 {
	t.Helper()
	l, err := testStore.GetStatementLine(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, l)
	return l.Version
}

func TestStatementLineVersion_AdvancesOnlyOnRealChange(t *testing.T) {
	f := setupIsolationFixture(t, "line-version")
	ctx := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	v1 := lineVersion(t, ctx, f.statementLineID)
	require.EqualValues(t, 1, v1)

	// An UPDATE that changes nothing does not advance it (bulk no-op updates must not churn ETags).
	_, err := testPool.Exec(context.Background(), `UPDATE statement_lines SET status = status WHERE statement_line_id = $1`, f.statementLineID)
	require.NoError(t, err)
	require.Equal(t, v1, lineVersion(t, ctx, f.statementLineID))

	// A caller cannot set it.
	_, err = testPool.Exec(context.Background(), `UPDATE statement_lines SET version = 99 WHERE statement_line_id = $1`, f.statementLineID)
	require.NoError(t, err)
	require.Equal(t, v1, lineVersion(t, ctx, f.statementLineID))

	require.NoError(t, testStore.FlagException(ctx, f.tenantID, f.statementLineID, "why", "p-1"))
	require.Equal(t, v1+1, lineVersion(t, ctx, f.statementLineID))
}

func TestExpectedVersion_LineCommands(t *testing.T) {
	f := setupIsolationFixture(t, "line-expver")
	base := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	v := lineVersion(t, base, f.statementLineID)

	stale := domain.WithExpectedVersion(base, v+5)
	require.ErrorIs(t, testStore.FlagException(stale, f.tenantID, f.statementLineID, "why", "p-1"), domain.ErrStaleVersion)
	require.ErrorIs(t, testStore.ProposeMatch(stale, f.tenantID, f.statementLineID, uuid.NewString(), "p-1"), domain.ErrStaleVersion)
	require.Equal(t, v, lineVersion(t, base, f.statementLineID), "a refused command changes nothing")

	require.NoError(t, testStore.FlagException(domain.WithExpectedVersion(base, v), f.tenantID, f.statementLineID, "why", "p-1"))

	// The same If-Match is now stale: two reviewers cannot both act on the same read.
	require.ErrorIs(t, testStore.UnmatchWithReason(domain.WithExpectedVersion(base, v), f.tenantID, f.statementLineID, "r", "p-2"), domain.ErrStaleVersion)

	// No expected version in the context: nothing is checked (internal callers).
	require.NoError(t, testStore.ProposeMatch(base, f.tenantID, f.statementLineID, uuid.NewString(), "p-1"))
}

func TestIdempotentLineCommand_ReplayAndConflict(t *testing.T) {
	f := setupIsolationFixture(t, "line-idem")
	base := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	const route = "/v1/statement-lines/{statement_line_id}/exception"
	key := uuid.NewString()
	v := lineVersion(t, base, f.statementLineID)

	ctx := domain.WithExpectedVersion(idemCtx("p-1", route, key, h64("a")), v)
	ctx = svcmiddleware.WithTenant(ctx, f.tenantID)
	require.NoError(t, testStore.FlagException(ctx, f.tenantID, f.statementLineID, "why", "p-1"))
	after, err := testStore.GetStatementLine(base, f.statementLineID)
	require.NoError(t, err)

	// Replay: the stored line, not a second transition (which would be ErrInvalidTransition), and no version change.
	replayCtx := svcmiddleware.WithTenant(idemCtx("p-1", route, key, h64("a")), f.tenantID)
	err = testStore.FlagException(replayCtx, f.tenantID, f.statementLineID, "why", "p-1")
	replay, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
	require.Equal(t, 200, replay.Status)
	want, _ := json.Marshal(after)
	require.JSONEq(t, string(want), string(replay.Body))
	require.Equal(t, after.Version, lineVersion(t, base, f.statementLineID))

	// Same key, different request.
	err = testStore.FlagException(svcmiddleware.WithTenant(idemCtx("p-1", route, key, h64("b")), f.tenantID), f.tenantID, f.statementLineID, "why", "p-1")
	require.ErrorIs(t, err, domain.ErrIdempotencyKeyConflict)

	// A refused command (line already EXCEPTION) leaves a fresh key unconsumed.
	k2 := uuid.NewString()
	before := claimRows(t, f.tenantID)
	err = testStore.FlagException(svcmiddleware.WithTenant(idemCtx("p-1", route, k2, h64("c")), f.tenantID), f.tenantID, f.statementLineID, "again", "p-1")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	require.Equal(t, before, claimRows(t, f.tenantID))
}

func TestIdempotentLineCommand_ConfirmReplaysConfirmedLine(t *testing.T) {
	f := setupIsolationFixture(t, "line-idem-confirm")
	base := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	require.NoError(t, testStore.ProposeMatch(base, f.tenantID, f.statementLineID, uuid.NewString(), "maker"))
	const route = "/v1/statement-lines/{statement_line_id}/confirm-match"
	key := uuid.NewString()
	ctx := svcmiddleware.WithTenant(idemCtx("checker", route, key, h64("x")), f.tenantID)
	confirmed, err := testStore.ConfirmMatch(ctx, f.tenantID, f.statementLineID, "checker")
	require.NoError(t, err)
	require.Equal(t, domain.StatementLineStatusMatched, confirmed.Status)

	_, err = testStore.ConfirmMatch(ctx, f.tenantID, f.statementLineID, "checker")
	replay, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
	var got domain.StatementLine
	require.NoError(t, json.Unmarshal(replay.Body, &got))
	require.Equal(t, domain.StatementLineStatusMatched, got.Status)
	require.Equal(t, f.statementLineID, got.StatementLineID)
}

// ── the other command families: one record per key, replay returns the stored result ────────────────────────────

func TestIdempotentCommands_PolicyConflictAndIngest(t *testing.T) {
	f := setupIsolationFixture(t, "idem-others")
	tctx := func(route, key, hash string) context.Context {
		return svcmiddleware.WithTenant(idemCtx("p-1", route, key, hash), f.tenantID)
	}

	t.Run("policy", func(t *testing.T) {
		req := domain.CreatePolicyRequest{TenantID: f.tenantID, LegalEntityID: f.entityID, EffectiveFrom: "2024-01-01",
			MaxUnmatchedCount: 10, MaxUnmatchedPct: exact.Must("0.5"), MaxUnresolvedAmount: exact.Must("1000.00"),
			Currency: "USD", Rationale: "r", CorrelationID: newCorr()}
		key := uuid.NewString()
		pol, err := testStore.CreatePolicy(tctx("/v1/reconciliation-policies", key, h64("p")), f.tenantID, req, "p-1")
		require.NoError(t, err)
		_, err = testStore.CreatePolicy(tctx("/v1/reconciliation-policies", key, h64("p")), f.tenantID, req, "p-1")
		replay, ok := domain.AsReplay(err)
		require.True(t, ok, "got %v", err)
		require.Equal(t, 201, replay.Status)
		var got domain.ReconciliationPolicy
		require.NoError(t, json.Unmarshal(replay.Body, &got))
		require.Equal(t, pol.PolicyVersion, got.PolicyVersion, "no second policy version was created")
	})

	t.Run("evidence conflict raise and resolve", func(t *testing.T) {
		req := domain.RaiseEvidenceConflictRequest{TenantID: f.tenantID, LegalEntityID: f.entityID, StatementLineID: f.statementLineID,
			PaymentID: uuid.NewString(), BankRecStatus: "MATCHED", ProviderConfirmedStatus: "FAILED", ConflictReason: "x",
			SourceEventID: uuid.NewString(), CorrelationID: newCorr()}
		key := uuid.NewString()
		c, created, err := testStore.RaiseEvidenceConflict(tctx("/v1/evidence-conflicts", key, h64("c")), f.tenantID, req)
		require.NoError(t, err)
		require.True(t, created)
		_, _, err = testStore.RaiseEvidenceConflict(tctx("/v1/evidence-conflicts", key, h64("c")), f.tenantID, req)
		replay, ok := domain.AsReplay(err)
		require.True(t, ok, "got %v", err)
		require.Equal(t, 201, replay.Status, "the original status, not the 200 of a duplicate")

		rkey := uuid.NewString()
		rroute := "/v1/evidence-conflicts/{conflict_id}/resolve"
		_, err = testStore.ResolveEvidenceConflict(tctx(rroute, rkey, h64("r")), f.tenantID, c.ConflictID, "p-1", "done")
		require.NoError(t, err)
		_, err = testStore.ResolveEvidenceConflict(tctx(rroute, rkey, h64("r")), f.tenantID, c.ConflictID, "p-1", "done")
		replay, ok = domain.AsReplay(err)
		require.True(t, ok, "a retried resolve replays instead of answering already-resolved: %v", err)
		require.Equal(t, 200, replay.Status)
	})

	t.Run("ingest", func(t *testing.T) {
		key := uuid.NewString()
		mk := func() *domain.StatementLine {
			return &domain.StatementLine{StatementLineID: uuid.NewString(), TenantID: f.tenantID, LegalEntityID: f.entityID,
				BankAccountID: f.bankAccountID, StatementDate: time.Now().UTC().Truncate(24 * time.Hour), Amount: exact.Must("5"),
				CurrencyCode: "USD", BankReference: "I-1", Status: domain.StatementLineStatusUnmatched, CorrelationID: ""}
		}
		first := mk()
		created, err := testStore.CreateStatementLine(tctx("/v1/statement-lines", key, h64("i")), first, "p-1")
		require.NoError(t, err)
		require.True(t, created)
		_, err = testStore.CreateStatementLine(tctx("/v1/statement-lines", key, h64("i")), mk(), "p-1")
		replay, ok := domain.AsReplay(err)
		require.True(t, ok, "got %v", err)
		var got domain.StatementLine
		require.NoError(t, json.Unmarshal(replay.Body, &got))
		require.Equal(t, first.StatementLineID, got.StatementLineID, "the same line, not a second one with no correlation id")
	})
}

// ── batch summary (auto-match, CTO directive D7) ─────────────────────────────────────────────────────────────

func TestRecordCommandResult_OneSummaryPerBatchKey(t *testing.T) {
	f := setupIsolationFixture(t, "batch-summary")
	base := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	claim := domain.IdempotencyClaim{PrincipalID: "p-1", RouteTemplate: "/v1/reconciliation-runs/{run_id}/auto-match", Key: uuid.NewString(), RequestHash: h64("batch")}

	require.NoError(t, testStore.RecordCommandResult(base, f.tenantID, claim, 200, map[string]any{"matched_count": 2}))
	rec, err := testStore.LookupCommand(base, f.tenantID, claim)
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, 200, rec.Status)

	// A twin that finished second gets the first one's stored summary, and writes nothing.
	err = testStore.RecordCommandResult(base, f.tenantID, claim, 200, map[string]any{"matched_count": 99})
	replay, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
	require.JSONEq(t, `{"matched_count":2}`, string(replay.Body))

	// A different request under the key is a conflict.
	other := claim
	other.RequestHash = h64("different")
	require.ErrorIs(t, testStore.RecordCommandResult(base, f.tenantID, other, 200, map[string]any{}), domain.ErrIdempotencyKeyConflict)
}

// Two batches (different keys) naming the same line: the database lets exactly one allocate it, whichever order they
// arrive in, and the loser is a business refusal, not a second allocation.
func TestAutoMatch_OverlappingBatchesAllocateALineOnce(t *testing.T) {
	f := setupIsolationFixture(t, "batch-overlap")
	journal := uuid.NewString()
	run := func(key string) error {
		ctx := svcmiddleware.WithTenant(idemCtx("p-1", "/v1/reconciliation-runs/{run_id}/auto-match#candidate", key, h64(key)), f.tenantID)
		return testStore.MatchStatementLine(ctx, f.tenantID, f.statementLineID, journal, "p-1")
	}
	errs := make(chan error, 2)
	go func() { errs <- run("am:batch-a") }()
	go func() { errs <- run("am:batch-b") }()
	a, b := <-errs, <-errs
	wins := 0
	for _, err := range []error{a, b} {
		if err == nil {
			wins++
		} else {
			require.True(t, domain.IsDomainError(err), "the loser is a business refusal, got %v", err)
		}
	}
	require.Equal(t, 1, wins, "exactly one batch allocates the line (got %v, %v)", a, b)
	var groups int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM bank_match_groups g
		JOIN bank_match_group_bank_items bi ON bi.match_group_id = g.match_group_id WHERE bi.statement_line_id = $1 AND g.status = 'CONFIRMED'`,
		f.statementLineID).Scan(&groups))
	require.Equal(t, 1, groups)
}
