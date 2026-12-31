package store_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
	"zoiko.io/board-resolutions-svc/internal/store"
)

// openTestPool connects to a real Postgres and reapplies the migrations from a
// clean slate. Skips (not fails) if TEST_DATABASE_URL isn't set — same
// convention as every other service in this platform.
//
// Both migrations are applied, in order: 000002 is what makes row-level
// security actually apply to this connection (see its own comment), so a suite
// that applied only 000001 would be testing a schema no deployment runs.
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

	_, filename, _, _ := runtime.Caller(0)
	base := filepath.Dir(filename)

	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS outbox_requeues, outbox_redrive_decisions, outbox_redrive_requests, outbox_events, board_resolution_proxy_revocations, board_resolution_external_adoptions, board_resolution_certifications, board_resolution_voting_restarts, board_resolution_ballot_rejections, board_resolution_ballots, board_resolution_entitlement_conflicts, board_resolution_proxy_delegations, board_resolution_entitlements, board_resolution_entitlement_snapshots, board_identity_bindings, board_voting_policies, board_resolution_roster_snapshots, board_resolution_conflicts, board_resolution_vote_invalidations, board_resolution_text_versions, board_meeting_transitions, board_resolution_votes, board_resolution_voter_roster, board_resolutions, board_meetings CASCADE;`)

	for _, name := range []string{
		"000001_initial_schema.up.sql",
		"000002_force_rls_and_constraints.up.sql",
		"000003_quorum_and_vote_ledger.up.sql",
		"000005_meeting_transitions.up.sql",
		"000006_resolution_lifecycle.up.sql",
		"000007_row_version.up.sql",
		"000008_roster_snapshots.up.sql",
		"000009_voting_policy_entitlements.up.sql",
		"000010_proxy_revocations.up.sql",
		"000011_containment_switches.up.sql",
		"000012_outbox_and_certification_containment.up.sql",
		"000013_opened_entitlement_snapshot_immutable.up.sql",
		"000014_outbox_governed_redrive.up.sql",
		"000015_tenant_wide_containment.up.sql",
	} {
		sql, err := os.ReadFile(filepath.Join(base, "../../deployments/migrations", name))
		if err != nil {
			t.Fatalf("failed to read migration %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("failed to apply migration %s: %v", name, err)
		}
	}

	return pool
}

// scoped runs a verification query with app.tenant_id installed, exactly as the
// store installs it for every statement it makes.
//
// The assertions here deliberately query the tables directly rather than
// through the store: a write must not be verified by the code that performed
// it. But a raw query carries no tenant scope, and once the row-level security
// policy actually applies -- which it does the moment the service connects as
// something other than a superuser -- an unscoped statement matches NO rows.
// A SELECT then reports "this row was never written" about a row that was, and
// an UPDATE reports no error while changing nothing at all, which is worse: the
// test proceeds against state it believes it arranged.
//
// Transaction-local, so no stale tenant is left on the pooled connection to
// silently scope a later query to the wrong tenant.
func scoped(t *testing.T, pool *pgxpool.Pool, tenantID string, fn func(tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("verification tx begin failed: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatalf("installing the verification tenant scope failed: %v", err)
	}
	fn(tx)
}

// scopedWrite is scoped's committing sibling, for a scoped statement that is
// test SETUP rather than verification.
//
// Keeping them separate rather than adding a bool: a rollback where a commit was
// meant leaves the test running against state it believes it arranged, and the
// failure surfaces as a wrong assertion about the SERVICE rather than about the
// harness. That is precisely what happened here before this existed.
func scopedWrite(t *testing.T, pool *pgxpool.Pool, tenantID string, fn func(tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("setup tx begin failed: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatalf("installing the setup tenant scope failed: %v", err)
	}
	fn(tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("setup tx commit failed: %v", err)
	}
	committed = true
}

// requireThrowawayDatabase refuses to run against anything not recognisably
// disposable. This suite DROPs board_meetings and board_resolutions, and those
// rows are the record of what a board decided and who put it into force. Only
// the database NAME vouches for it; a password that happens to contain "test"
// must not.
func requireThrowawayDatabase(t *testing.T, dsn string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("refusing to run: TEST_DATABASE_URL is not a parseable URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.Contains(strings.ToLower(dbName), "test") {
		t.Fatalf("refusing to run: TEST_DATABASE_URL names database %q, which is not recognisably "+
			"disposable, and this suite DROPs board_meetings and board_resolutions. Use "+
			"board_resolutions_test (or CI's testdb), not board_resolutions.", dbName)
	}
}

func tenantCtx(tenantID string) context.Context {
	return middleware.WithTenant(context.Background(), tenantID)
}

func newResolution(legalEntityID, createdBy string) *domain.BoardResolution {
	return &domain.BoardResolution{
		LegalEntityID:    legalEntityID,
		ResolutionNumber: "RES-2026-001",
		Title:            "Approve Annual Budget",
		Content:          "Resolved that the 2026 budget be approved.",
		Category:         domain.ResolutionCategoryFinancial,
		EffectiveFrom:    "2026-01-01",
		CreatedBy:        createdBy,
	}
}

func newMeeting(legalEntityID, createdBy string) *domain.BoardMeeting {
	return &domain.BoardMeeting{
		LegalEntityID: legalEntityID,
		Title:         "Q1 Board Meeting",
		ScheduledAt:   time.Now().UTC().Add(24 * time.Hour),
		Location:      "Boardroom",
		EffectiveFrom: "2026-01-01",
		CreatedBy:     createdBy,
	}
}

// The headline defect: every read carried no tenant predicate and relied on a
// row-level security policy that did not apply, because the service connects
// as the table owner and the tables were not FORCE ROW LEVEL SECURITY. One
// tenant could read another's board resolutions by id.
func TestPgStore_GetResolution_IsTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(tenantCtx("tenant-a"), r); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := s.GetResolution(tenantCtx("tenant-a"), r.ResolutionID)
	if err != nil {
		t.Fatalf("own-tenant read: %v", err)
	}
	if got.Title != r.Title {
		t.Fatalf("own-tenant read returned %q, want %q", got.Title, r.Title)
	}

	_, err = s.GetResolution(tenantCtx("tenant-b"), r.ResolutionID)
	if !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("cross-tenant read returned %v, want ErrResolutionNotFound", err)
	}
}

func TestPgStore_GetMeeting_IsTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	m := newMeeting("le-us", "secretary-1")
	if err := s.CreateMeeting(tenantCtx("tenant-a"), m); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.GetMeeting(tenantCtx("tenant-b"), m.MeetingID); !errors.Is(err, domain.ErrMeetingNotFound) {
		t.Fatalf("cross-tenant read returned %v, want ErrMeetingNotFound", err)
	}
}

func TestPgStore_ListsAreTenantScopedAndPaged(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	for i := 0; i < 3; i++ {
		r := newResolution("le-us", "drafter-1")
		r.ResolutionNumber = "RES-" + strconv.Itoa(i)
		if err := s.CreateResolution(tenantCtx("tenant-a"), r); err != nil {
			t.Fatalf("seed tenant-a: %v", err)
		}
	}
	if err := s.CreateResolution(tenantCtx("tenant-b"), newResolution("le-us", "drafter-9")); err != nil {
		t.Fatalf("seed tenant-b: %v", err)
	}

	all, err := s.ListResolutions(tenantCtx("tenant-a"), domain.ResolutionFilter{Limit: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("tenant-a sees %d resolutions, want exactly its own 3", len(all))
	}
	for _, r := range all {
		if r.TenantID != "tenant-a" {
			t.Fatalf("tenant-a's list contained a %s row", r.TenantID)
		}
	}

	page, err := s.ListResolutions(tenantCtx("tenant-a"), domain.ResolutionFilter{Limit: 2})
	if err != nil {
		t.Fatalf("paged list: %v", err)
	}
	rest, err := s.ListResolutions(tenantCtx("tenant-a"), domain.ResolutionFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("offset list: %v", err)
	}
	if len(page) != 2 || len(rest) != 1 {
		t.Fatalf("paging returned %d then %d rows, want 2 then 1", len(page), len(rest))
	}
	for _, a := range page {
		for _, b := range rest {
			if a.ResolutionID == b.ResolutionID {
				t.Fatalf("resolution %s appeared on both pages", a.ResolutionID)
			}
		}
	}
}

// A resolution may cite a meeting, but only one of this tenant's meetings.
// meeting_id used to be written verbatim with no check at all.
func TestPgStore_CreateResolution_RejectsAnotherTenantsMeeting(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	m := newMeeting("le-us", "secretary-1")
	if err := s.CreateMeeting(tenantCtx("tenant-a"), m); err != nil {
		t.Fatalf("create meeting: %v", err)
	}

	r := newResolution("le-uk", "drafter-9")
	r.MeetingID = m.MeetingID
	if err := s.CreateResolution(tenantCtx("tenant-b"), r); !errors.Is(err, domain.ErrMeetingNotFound) {
		t.Fatalf("filing a resolution against another tenant's meeting returned %v, want ErrMeetingNotFound", err)
	}

	// The tenant that owns the meeting may of course cite it.
	own := newResolution("le-us", "drafter-1")
	own.MeetingID = m.MeetingID
	if err := s.CreateResolution(tenantCtx("tenant-a"), own); err != nil {
		t.Fatalf("own-tenant meeting reference rejected: %v", err)
	}
}

// Quorum and voter eligibility are evaluated against a frozen as-of
// entitlement population (LEG-04 §6.1) — a non-roster principal must not be
// able to vote at all.
func TestPgStore_CastVote_RefusesNonRosterVoter(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2"}, 2, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "not-a-director", domain.VoteFor, "not-a-director", false); !errors.Is(err, domain.ErrNotEligibleVoter) {
		t.Fatalf("non-roster vote returned %v, want ErrNotEligibleVoter", err)
	}
}

// A voter may cast at most one vote on a resolution — a vote is evidence
// once cast, not a mutable field.
func TestPgStore_CastVote_RefusesDoubleVote(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("first vote: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteAgainst, "director-1", false); !errors.Is(err, domain.ErrAlreadyVoted) {
		t.Fatalf("second vote returned %v, want ErrAlreadyVoted", err)
	}
}

// A vote may only be cast while the resolution is OPEN.
func TestPgStore_CastVote_RefusedBeforeVotingOpens(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); !errors.Is(err, domain.ErrResolutionNotOpen) {
		t.Fatalf("vote before OpenVoting returned %v, want ErrResolutionNotOpen", err)
	}
}

// OpenVoting refuses an empty roster and a threshold outside [1, roster size]
// — a resolution cannot be opened for voting against an unachievable or
// nonexistent entitlement population.
func TestPgStore_OpenVoting_ValidatesRosterAndThreshold(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, nil, 1, ""); !errors.Is(err, domain.ErrEmptyRoster) {
		t.Fatalf("empty roster returned %v, want ErrEmptyRoster", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 2, ""); !errors.Is(err, domain.ErrInvalidQuorumThreshold) {
		t.Fatalf("threshold above roster size returned %v, want ErrInvalidQuorumThreshold", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 0, ""); !errors.Is(err, domain.ErrInvalidQuorumThreshold) {
		t.Fatalf("zero threshold returned %v, want ErrInvalidQuorumThreshold", err)
	}
}

// The actual headline fix: a resolution with fewer votes cast than the
// frozen quorum threshold must resolve FAILED on close, even if every vote
// cast was FOR. Before this, nothing checked the tally against anything.
func TestPgStore_CloseVoting_FailsWhenQuorumNotMet(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2", "director-3"}, 2, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote: %v", err)
	}

	res, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{})
	if err != nil {
		t.Fatalf("close voting: %v", err)
	}
	if res.Status != domain.ResolutionStatusFailed {
		t.Fatalf("status is %s, want FAILED (1 of 3 voted, quorum threshold 2)", res.Status)
	}
}

// Quorum met and a FOR majority resolves PASSED, attributed to the closer.
func TestPgStore_CloseVoting_PassesWhenQuorumMetAndForMajority(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2", "director-3"}, 2, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote 1: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-2", domain.VoteFor, "director-2", false); err != nil {
		t.Fatalf("vote 2: %v", err)
	}

	res, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{})
	if err != nil {
		t.Fatalf("close voting: %v", err)
	}
	if res.Status != domain.ResolutionStatusPassed {
		t.Fatalf("status is %s, want PASSED", res.Status)
	}
	if res.PassedBy == nil || *res.PassedBy != "chairperson-1" {
		t.Fatalf("passed_by is %v, want the principal who closed voting", res.PassedBy)
	}
}

// Quorum met but AGAINST >= FOR resolves FAILED, not PASSED.
func TestPgStore_CloseVoting_FailsWhenAgainstMajority(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2"}, 2, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote 1: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-2", domain.VoteAgainst, "director-2", false); err != nil {
		t.Fatalf("vote 2: %v", err)
	}

	res, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{})
	if err != nil {
		t.Fatalf("close voting: %v", err)
	}
	if res.Status != domain.ResolutionStatusFailed {
		t.Fatalf("status is %s, want FAILED (1-1 tie)", res.Status)
	}
}

// Closing twice must be refused the second time.
func TestPgStore_CloseVoting_RefusedOnceFinal(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote: %v", err)
	}
	if _, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{}); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if _, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-2", &domain.CloseVotingRequest{}); !errors.Is(err, domain.ErrResolutionNotOpen) {
		t.Fatalf("second close returned %v, want ErrResolutionNotOpen", err)
	}
}

// Segregation of duties is re-checked against the locked row, because the
// handler's own check runs against a read that is stale by the time the write
// happens.
func TestPgStore_CloseVoting_SelfApprovalIsRefusedAtTheWrite(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CloseVoting(ctx, r.ResolutionID, "drafter-1", &domain.CloseVotingRequest{}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self-close returned %v, want ErrSelfApprovalNotAllowed", err)
	}
}

// Only a PASSED resolution may be superseded.
func TestPgStore_SupersedeResolution_RefusedUnlessPassed(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.SupersedeResolution(ctx, r.ResolutionID, &domain.SupersedeResolutionRequest{SupersededBy: "res-999"}); !errors.Is(err, domain.ErrResolutionNotPassed) {
		t.Fatalf("supersede of a PROPOSED resolution returned %v, want ErrResolutionNotPassed", err)
	}
}

func TestPgStore_SupersedeResolution_MarksSupersededAndRecordsReplacement(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote: %v", err)
	}
	if _, err := s.CloseVoting(ctx, r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{}); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The replacing resolution must itself be a decided (passed/executed) resolution of the same entity.
	repl := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, repl); err != nil {
		t.Fatalf("create replacement: %v", err)
	}
	if _, err := s.SupersedeResolution(ctx, r.ResolutionID, &domain.SupersedeResolutionRequest{SupersededBy: repl.ResolutionID}); !errors.Is(err, domain.ErrInvalidSupersession) {
		t.Fatalf("supersede by a merely proposed resolution returned %v, want ErrInvalidSupersession", err)
	}
	if _, err := s.OpenVoting(ctx, repl.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open replacement: %v", err)
	}
	if _, err := s.CastVote(ctx, repl.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote replacement: %v", err)
	}
	if _, err := s.CloseVoting(ctx, repl.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{}); err != nil {
		t.Fatalf("close replacement: %v", err)
	}
	if _, err := s.SupersedeResolution(ctx, r.ResolutionID, &domain.SupersedeResolutionRequest{SupersededBy: r.ResolutionID}); !errors.Is(err, domain.ErrInvalidSupersession) {
		t.Fatalf("self-supersession returned %v, want ErrInvalidSupersession", err)
	}

	res, err := s.SupersedeResolution(ctx, r.ResolutionID, &domain.SupersedeResolutionRequest{SupersededBy: repl.ResolutionID})
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if res.Status != domain.ResolutionStatusSuperseded {
		t.Fatalf("status is %s, want SUPERSEDED", res.Status)
	}
	if res.SupersededBy == nil || *res.SupersededBy != repl.ResolutionID {
		t.Fatalf("superseded_by is %v, want %s", res.SupersededBy, repl.ResolutionID)
	}
}

// GetQuorumEvidence reports the frozen roster size, threshold, and tally —
// the read surface LEG-04 names explicitly.
func TestPgStore_GetQuorumEvidence_ReportsFrozenStateAndTally(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2", "director-3"}, 2, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); err != nil {
		t.Fatalf("vote 1: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-2", domain.VoteAgainst, "director-2", false); err != nil {
		t.Fatalf("vote 2: %v", err)
	}

	ev, err := s.GetQuorumEvidence(ctx, r.ResolutionID)
	if err != nil {
		t.Fatalf("get quorum evidence: %v", err)
	}
	if ev.RosterSize != 3 || ev.QuorumThreshold != 2 || ev.VotesCast != 2 {
		t.Fatalf("evidence = %+v, want roster 3, threshold 2, cast 2", ev)
	}
	if !ev.QuorumMet {
		t.Fatalf("quorum should be met: 2 cast >= threshold 2")
	}
}

// A write must not be able to conclude another tenant's resolution.
func TestPgStore_Transitions_AreTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(tenantCtx("tenant-a"), r); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := s.OpenVoting(tenantCtx("tenant-b"), r.ResolutionID, []string{"director-1"}, 1, ""); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("cross-tenant open voting returned %v, want ErrResolutionNotFound", err)
	}
	if _, err := s.CastVote(tenantCtx("tenant-b"), r.ResolutionID, "director-1", domain.VoteFor, "director-1", false); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("cross-tenant vote returned %v, want ErrResolutionNotFound", err)
	}
	if _, err := s.CloseVoting(tenantCtx("tenant-b"), r.ResolutionID, "chairperson-1", &domain.CloseVotingRequest{}); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("cross-tenant close returned %v, want ErrResolutionNotFound", err)
	}
}

// The tenant id arrives on a request header. It used to be interpolated into
// the SQL that installs the RLS context: `SET LOCAL app.tenant_id = '<header>'`.
func TestPgStore_TenantIDIsNotInterpolatedIntoSQL(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	// Seed a row that must survive.
	if err := s.CreateResolution(tenantCtx("tenant-a"), newResolution("le-us", "drafter-1")); err != nil {
		t.Fatalf("seed: %v", err)
	}

	injected := "x'; DROP TABLE board_resolutions; --"
	// The read is expected to find nothing (no such tenant); what matters is
	// that the statement does not execute and the table is still there.
	if _, err := s.ListResolutions(tenantCtx(injected), domain.ResolutionFilter{Limit: 10}); err != nil {
		t.Fatalf("injected tenant produced an error rather than an empty result: %v", err)
	}

	rows, err := s.ListResolutions(tenantCtx("tenant-a"), domain.ResolutionFilter{Limit: 10})
	if err != nil {
		t.Fatalf("the table did not survive an injected tenant id: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected the seeded resolution to still be there, found %d", len(rows))
	}
}

// A store call with no tenant must be refused, not run with an empty scope
// that reads as "this tenant has nothing".
func TestPgStore_WithoutTenant_IsRefused(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := context.Background()

	if _, err := s.ListResolutions(ctx, domain.ResolutionFilter{Limit: 10}); !errors.Is(err, domain.ErrTenantMissing) {
		t.Fatalf("list without tenant returned %v, want ErrTenantMissing", err)
	}
	if _, err := s.GetMeeting(ctx, "mtg-1"); !errors.Is(err, domain.ErrTenantMissing) {
		t.Fatalf("get without tenant returned %v, want ErrTenantMissing", err)
	}
	if err := s.CreateResolution(ctx, newResolution("le-us", "drafter-1")); !errors.Is(err, domain.ErrTenantMissing) {
		t.Fatalf("create without tenant returned %v, want ErrTenantMissing", err)
	}
}

// A malformed effective_from dies inside the driver on the DATE column and
// used to answer 500 — an outage status for a bad date in a form.
func TestPgStore_MalformedDate_IsAFieldErrorNotAnOutage(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	r := newResolution("le-us", "drafter-1")
	r.EffectiveFrom = "next tuesday"
	if err := s.CreateResolution(tenantCtx("tenant-a"), r); !errors.Is(err, domain.ErrInvalidField) {
		t.Fatalf("malformed date returned %v, want ErrInvalidField", err)
	}
}

// An unknown vote value is refused by the schema's CHECK constraint, not
// silently stored.
func TestPgStore_CastVote_UnknownVoteValueRejectedBySchema(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1"}, 1, ""); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "director-1", domain.Vote("MAYBE"), "director-1", false); err == nil {
		t.Fatal("the schema accepted an unknown vote value")
	}
}
