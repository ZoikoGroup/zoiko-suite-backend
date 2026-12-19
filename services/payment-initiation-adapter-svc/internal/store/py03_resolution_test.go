//go:build integration

package store_test

// Tracker PY-03 (payment-initiation-adapter A5, BNK-06 manual resolution, BNK-07 SoD; CTO directive ZS-FIN-CTO-002
// P1, B19): resolving an ambiguous attempt is two people's. An independent resolver proposes the outcome with its
// evidence; a second reviewer, neither the creator nor the proposer, confirms it (the attempt changes and the spec's
// outcome event is published once, in the same transaction) or declines it (the attempt stays unknown). The database
// refuses the same things the service does.
// Run as the unprivileged application role, so row-level security and the CHECKs are really in force.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/store"
)

// py03Ambiguous returns an attempt created by "maker" and left PENDING_UNKNOWN.
func py03Ambiguous(t *testing.T, st *store.PgStore, tenant string) *domain.PaymentInitiationAttempt {
	t.Helper()
	a := newBound(t, st, tenant)
	a, err := st.MarkPendingUnknown(tctx(tenant), a.AttemptID, "maker", "corr-amb")
	require.NoError(t, err)
	require.Equal(t, domain.StatusPendingUnknown, a.Status)
	return a
}

// py03Payload is the payload of the only outbox event of that suffix for the attempt.
func py03Payload(t *testing.T, tenant, attemptID, suffix string) map[string]any {
	t.Helper()
	require.Equal(t, 1, outboxCount(t, tenant, attemptID, suffix), "exactly one %s event", suffix)
	var raw string
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE $3`,
		tenant, attemptID, "%"+suffix).Scan(&raw))
	var p map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &p), raw)
	if data, ok := p["data"].(map[string]any); ok {
		return data
	}
	return p
}

const (
	py03Proposer = "ops-resolver"
	py03Reviewer = "ops-reviewer"
)

func py03Submitted() domain.ResolveAmbiguousRequest {
	return domain.ResolveAmbiguousRequest{ResolvedStatus: domain.StatusSubmitted, Note: "provider query shows it accepted",
		EvidenceRef: "query-provider:result-9", ProviderRef: "PRV-123"}
}

func py03Propose(t *testing.T, st *store.PgStore, tenant, attemptID, by string, req domain.ResolveAmbiguousRequest) *domain.ResolutionProposal {
	t.Helper()
	p, replayed, err := st.ProposeResolution(tctx(tenant), attemptID, req, by)
	require.NoError(t, err)
	require.False(t, replayed)
	return p
}

func py03Status(t *testing.T, st *store.PgStore, tenant, attemptID string) domain.AttemptStatus {
	t.Helper()
	cur, err := st.FindAttempt(tctx(tenant), attemptID)
	require.NoError(t, err)
	return cur.Status
}

func py03Events(t *testing.T, tenant, attemptID string) int {
	t.Helper()
	return outboxCount(t, tenant, attemptID, ".submitted") + outboxCount(t, tenant, attemptID, ".rejected")
}

func TestPY03_AConfirmedProposalPublishesTheOutcomeOnce(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	assert.Equal(t, domain.ProposalPendingReview, p.Status)
	assert.Equal(t, domain.ResolutionDigest(a.AttemptID, py03Submitted()), p.PayloadDigest)
	assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID), "a proposal changes nothing")
	assert.Equal(t, 0, py03Events(t, tenant, a.AttemptID), "and publishes nothing")

	// The same proposer repeating the proposal gets it back; anything else while it is under review is refused.
	again, replayed, err := st.ProposeResolution(tctx(tenant), a.AttemptID, py03Submitted(), py03Proposer)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, p.ProposalID, again.ProposalID)
	other := py03Submitted()
	other.EvidenceRef = "statement-line:4"
	_, _, err = st.ProposeResolution(tctx(tenant), a.AttemptID, other, "ops-other")
	require.ErrorIs(t, err, domain.ErrResolutionPendingReview)
	_, _, err = st.ProposeResolution(tctx(tenant), a.AttemptID, other, py03Proposer)
	require.ErrorIs(t, err, domain.ErrResolutionPendingReview, "the proposer changing the evidence is a new proposal, not a replay")

	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Proposer, "c")
	require.ErrorIs(t, err, domain.ErrReviewerIsProposer)
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, "maker", "c")
	require.ErrorIs(t, err, domain.ErrReviewerIsCreator)
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, uuid.NewString(), py03Reviewer, "c")
	require.ErrorIs(t, err, domain.ErrResolutionProposalNotFound)
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, "not-a-uuid", py03Reviewer, "c")
	require.ErrorIs(t, err, domain.ErrResolutionProposalNotFound)
	assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID))

	got, err := st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "corr-confirm")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusSubmitted, got.Status)
	assert.Equal(t, "query-provider:result-9", got.ResolutionEvidenceRef)
	assert.Equal(t, py03Proposer, got.ResolvedByPrincipalID)
	assert.Equal(t, py03Reviewer, got.ResolutionConfirmedByPrincipalID)
	assert.Equal(t, p.ProposalID, got.ResolutionProposalID)
	assert.Equal(t, "PRV-123", got.ProviderRequestID)
	assert.NotNil(t, got.ResolvedAt)
	assert.NotNil(t, got.SubmittedAt, "a payment resolved as submitted has a submission time")

	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, got.ResolutionConfirmedByPrincipalID, cur.ResolutionConfirmedByPrincipalID)
	assert.Equal(t, got.ResolutionProposalID, cur.ResolutionProposalID)

	data := py03Payload(t, tenant, a.AttemptID, ".submitted")
	assert.Equal(t, "MANUAL", data["resolution"])
	assert.Equal(t, "query-provider:result-9", data["evidence_ref"])
	assert.Equal(t, "PRV-123", data["provider_ref"])
	assert.Equal(t, p.ProposalID, data["resolution_proposal_id"])
	assert.Equal(t, p.PayloadDigest, data["resolution_digest"])
	assert.Equal(t, py03Proposer, data["proposed_by_principal_id"])
	assert.Equal(t, py03Reviewer, data["confirmed_by_principal_id"])
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".rejected"))
	var actor string
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT convert_from(payload, 'UTF8')::jsonb->>'actorid' FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%.submitted'`,
		tenant, a.AttemptID).Scan(&actor))
	assert.Equal(t, py03Reviewer, actor, "the event's actor is the person who confirmed it")

	// A repeated confirmation is answered, publishes nothing more; another review is refused.
	replay, err := st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "corr-2")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusSubmitted, replay.Status)
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, "ops-third", "c")
	require.ErrorIs(t, err, domain.ErrResolutionProposalDecided)
	_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, "ops-third", "too late")
	require.ErrorIs(t, err, domain.ErrResolutionProposalDecided)
	_, _, err = st.ProposeResolution(tctx(tenant), a.AttemptID, other, "ops-other")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, 1, py03Events(t, tenant, a.AttemptID))

	evs, err := st.ListEvents(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	seen := map[string]string{}
	for _, e := range evs {
		seen[e.EventType] += e.ActorPrincipalID + ";"
	}
	assert.Equal(t, py03Proposer+";", seen[domain.EventResolutionProposed])
	assert.Equal(t, py03Reviewer+";", seen[domain.EventAmbiguousResolved], "the history records the confirmation once, by the reviewer")
}

func TestPY03_AConfirmedRejectionPublishesTheRejection(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusRejectedBeforeSubmission, Note: "provider confirms no debit or execution is possible",
		EvidenceRef: "provider-ticket:4711"})
	got, err := st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "c")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusRejectedBeforeSubmission, got.Status)
	assert.Equal(t, "provider confirms no debit or execution is possible", got.RejectionReason)
	assert.Empty(t, got.ProviderRequestID, "a payment that was never submitted has no provider reference")
	assert.Nil(t, got.SubmittedAt)
	data := py03Payload(t, tenant, a.AttemptID, ".rejected")
	assert.Equal(t, "MANUAL", data["resolution"])
	assert.Equal(t, "provider-ticket:4711", data["evidence_ref"])
	assert.Equal(t, py03Reviewer, data["confirmed_by_principal_id"])
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".submitted"))
}

// Inconclusive: a declined proposal leaves the attempt PENDING_UNKNOWN, publishes nothing, and a new proposal can be made.
func TestPY03_ADeclinedProposalLeavesTheAttemptUnknown(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusRejectedBeforeSubmission, Note: "no response", EvidenceRef: "timeout-log:1"})
	_, err := st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Proposer, "x")
	require.ErrorIs(t, err, domain.ErrReviewerIsProposer)
	_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, "maker", "x")
	require.ErrorIs(t, err, domain.ErrReviewerIsCreator)

	reason := "absence of a response is not proof the payment was not sent"
	d, err := st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, reason)
	require.NoError(t, err)
	assert.Equal(t, domain.ProposalDeclined, d.Status)
	assert.Equal(t, reason, d.ReviewNote)
	assert.Equal(t, py03Reviewer, d.ReviewedByPrincipalID)
	again, err := st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, reason)
	require.NoError(t, err, "a repeated decline is answered")
	assert.Equal(t, d.ReviewedAt, again.ReviewedAt)
	_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "a different reason")
	require.ErrorIs(t, err, domain.ErrResolutionProposalDecided, "a decision is not rewritten by its reviewer")
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, "ops-third", "c")
	require.ErrorIs(t, err, domain.ErrResolutionProposalDecided)
	assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID))
	assert.Equal(t, 0, py03Events(t, tenant, a.AttemptID))

	next := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	list, err := st.ListResolutionProposals(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, domain.ProposalDeclined, list[0].Status)
	assert.Equal(t, next.ProposalID, list[1].ProposalID)
}

// A send after the proposal (a retry that came back unknown again) makes it stale: the evidence judged an earlier send.
func TestPY03_AProposalOvertakenByASendCannotBeConfirmed(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	_, err := testPool.Exec(tctx(tenant), `UPDATE payment_initiation_attempts SET send_count = send_count + 1 WHERE attempt_id = $1`, a.AttemptID)
	require.NoError(t, err)
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "c")
	require.ErrorIs(t, err, domain.ErrResolutionProposalStale)
	assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID))
	assert.Equal(t, 0, py03Events(t, tenant, a.AttemptID))
	_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "stale: sent again")
	require.NoError(t, err, "a stale proposal is declined")

	// An attempt no longer unknown (here resolved by the provider's own answer) cannot take a proposal's outcome.
	b := py03Ambiguous(t, st, tenant)
	q := py03Propose(t, st, tenant, b.AttemptID, py03Proposer, py03Submitted())
	_, err = st.MarkSubmitted(tctx(tenant), b.AttemptID, "PRV-REAL", "resp-1", "provider", "c")
	if err == nil {
		_, err = st.ConfirmResolution(tctx(tenant), b.AttemptID, q.ProposalID, py03Reviewer, "c")
		require.ErrorIs(t, err, domain.ErrInvalidTransition)
		_, err = st.DeclineResolution(tctx(tenant), b.AttemptID, q.ProposalID, py03Reviewer, "the provider answered")
		require.NoError(t, err)
	}
}

func TestPY03_TheCreatorCannotProposeOrReview(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	_, _, err := st.ProposeResolution(tctx(tenant), a.AttemptID, py03Submitted(), "maker")
	require.ErrorIs(t, err, domain.ErrResolverIsCreator)
	list, err := st.ListResolutionProposals(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Empty(t, list, "nothing recorded")
}

func py03Constraint(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code + " " + pgErr.ConstraintName
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// py03Raw runs sql in a transaction that is always rolled back.
func py03Raw(t *testing.T, tenant string, sql string, args ...any) error {
	t.Helper()
	ctx := tctx(tenant)
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

// The database holds the rules for any writer.
func TestPY03_TheDatabaseHoldsTheReview(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())

	insert := `INSERT INTO ambiguous_resolution_proposals (proposal_id, tenant_id, attempt_id, proposed_status, note, evidence_ref,
		provider_ref, payload_digest, send_count_at_proposal, proposed_by_principal_id, status)
		VALUES ($1, $2, $3, 'SUBMITTED', 'n', 'e', 'PRV', repeat('a', 64), 0, $4, $5)`
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"the creator proposes": {py03Raw(t, tenant, insert, uuid.NewString(), tenant, a.AttemptID, "maker", "DECLINED"), "23514 sod_resolution_proposer_not_creator"},
		"a second pending":     {py03Raw(t, tenant, insert, uuid.NewString(), tenant, a.AttemptID, "ops-2", "PENDING_REVIEW"), "23505 uq_resolution_proposal_one_pending"},
		"the proposer confirms": {py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET status = 'CONFIRMED', reviewed_by_principal_id = proposed_by_principal_id,
			reviewed_at = now() WHERE proposal_id = $1`, p.ProposalID), "23514 sod_resolution_reviewer_not_proposer"},
		"the creator confirms": {py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET status = 'CONFIRMED', reviewed_by_principal_id = 'maker',
			reviewed_at = now() WHERE proposal_id = $1`, p.ProposalID), "23514 sod_resolution_reviewer_not_creator"},
		"a decline without reason": {py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET status = 'DECLINED', reviewed_by_principal_id = 'ops-r',
			reviewed_at = now() WHERE proposal_id = $1`, p.ProposalID), "23514 resolution_proposal_decline_has_reason"},
		"a review without reviewer": {py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET status = 'CONFIRMED' WHERE proposal_id = $1`, p.ProposalID),
			"23514 resolution_proposal_review_shape"},
		"a submitted outcome without provider ref": {py03Raw(t, tenant, strings.Replace(insert, "'PRV'", "''", 1), uuid.NewString(), tenant, a.AttemptID, "ops-2", "PENDING_REVIEW"),
			"23514 resolution_proposal_has_evidence"},
		"the attempt resolved without a proposal": {py03Raw(t, tenant, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
			resolution_evidence_ref = 'e', resolved_by_principal_id = 'ops-r' WHERE attempt_id = $1`, a.AttemptID), "23514 payment_attempts_resolution_reviewed"},
		"the attempt confirmed by its proposer": {py03Raw(t, tenant, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
			resolution_evidence_ref = 'e', resolved_by_principal_id = 'ops-r', resolution_proposal_id = $2, resolution_confirmed_by_principal_id = 'ops-r'
			WHERE attempt_id = $1`, a.AttemptID, p.ProposalID), "23514 payment_attempts_resolution_reviewed"},
	} {
		assert.Equal(t, c.want, py03Constraint(c.err), name)
	}
	for name, err := range map[string]error{
		"content changed": py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET evidence_ref = 'other' WHERE proposal_id = $1`, p.ProposalID),
		"deleted":         py03Raw(t, tenant, `DELETE FROM ambiguous_resolution_proposals WHERE proposal_id = $1`, p.ProposalID),
		"another tenant":  py03Raw(t, tenant, insert, uuid.NewString(), uuid.NewString(), a.AttemptID, "ops-2", "DECLINED"),
	} {
		assert.Error(t, err, name)
	}
	// Another tenant cannot attach a proposal to this tenant's attempt, even under its own tenant context (the row passes
	// that tenant's RLS; the trigger compares it with the attempt's tenant).
	b := py03Ambiguous(t, st, tenant)
	other := uuid.NewString()
	err := py03Raw(t, other, insert, uuid.NewString(), other, b.AttemptID, "ops-2", "PENDING_REVIEW")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "belongs to its attempt's tenant")

	// Valid controls: the same raw writes with the rules met succeed.
	assert.NoError(t, py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET status = 'DECLINED', reviewed_by_principal_id = 'ops-r',
		reviewed_at = now(), review_note = 'inconclusive' WHERE proposal_id = $1`, p.ProposalID))
	assert.NoError(t, py03Raw(t, tenant, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
		resolution_evidence_ref = 'e', resolved_by_principal_id = 'ops-r', resolution_proposal_id = $2, resolution_confirmed_by_principal_id = 'ops-c'
		WHERE attempt_id = $1`, a.AttemptID, p.ProposalID))

	// A decided proposal never changes.
	_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "inconclusive")
	require.NoError(t, err)
	assert.Error(t, py03Raw(t, tenant, `UPDATE ambiguous_resolution_proposals SET review_note = 'rewritten' WHERE proposal_id = $1`, p.ProposalID))
}

// 000011's CHECKs still hold for any writer: a raw UPDATE that skips the evidence or lets the creator resolve is refused
// (with a proposal and a second person present, so only the rule under test is broken).
func TestPY03_TheDatabaseRefusesAResolutionWithoutEvidenceOrByTheCreator(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	for name, c := range map[string]struct {
		set        string
		constraint string
	}{
		"no evidence":      {`resolution_evidence_ref = '', resolved_by_principal_id = 'ops'`, "payment_attempts_resolution_has_evidence"},
		"blank evidence":   {`resolution_evidence_ref = '   ', resolved_by_principal_id = 'ops'`, "payment_attempts_resolution_has_evidence"},
		"no resolver":      {`resolution_evidence_ref = 'e', resolved_by_principal_id = ''`, "payment_attempts_resolution_has_evidence"},
		"creator resolves": {`resolution_evidence_ref = 'e', resolved_by_principal_id = 'maker'`, "payment_attempts_resolver_not_creator"},
	} {
		a := py03Ambiguous(t, st, tenant)
		p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
		err := py03Raw(t, tenant, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
			resolution_proposal_id = $2, resolution_confirmed_by_principal_id = 'ops-confirmer', `+c.set+` WHERE attempt_id = $1`, a.AttemptID, p.ProposalID)
		assert.Equal(t, "23514 "+c.constraint, py03Constraint(err), name)
	}
}

func TestPY03_ConcurrentReviewsHaveOneWinnerAndOneEvent(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	// Six resolvers propose at once: one proposal is recorded.
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, pending := 0, 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, replayed, err := st.ProposeResolution(tctx(tenant), a.AttemptID, py03Submitted(), "ops-resolver-"+string(rune('a'+i)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && !replayed:
				created++
			case errors.Is(err, domain.ErrResolutionPendingReview):
				pending++
			default:
				t.Errorf("propose: %v %v", replayed, err)
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, created)
	require.Equal(t, 5, pending)
	list, err := st.ListResolutionProposals(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	require.Len(t, list, 1)

	// Eight reviewers confirm or decline at once: one decision, at most one outcome event.
	won, decided := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			who := "ops-reviewer-" + string(rune('a'+i))
			var err error
			if i%2 == 0 {
				_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, list[0].ProposalID, who, "c")
			} else {
				_, err = st.DeclineResolution(tctx(tenant), a.AttemptID, list[0].ProposalID, who, "inconclusive")
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrResolutionProposalDecided):
				decided++
			default:
				t.Errorf("review: %v", err)
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, won, "exactly one review wins")
	require.Equal(t, 7, decided)
	assert.LessOrEqual(t, py03Events(t, tenant, a.AttemptID), 1, "never more than one outcome event")
	got, err := st.ListResolutionProposals(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	if got[0].Status == domain.ProposalConfirmed {
		assert.Equal(t, 1, py03Events(t, tenant, a.AttemptID))
		assert.Equal(t, domain.StatusSubmitted, py03Status(t, st, tenant, a.AttemptID))
	} else {
		assert.Equal(t, 0, py03Events(t, tenant, a.AttemptID))
		assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID))
	}
}

// Tenant isolation: another tenant can neither propose, review nor read.
func TestPY03_AnotherTenantCannotProposeOrReview(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	other := uuid.NewString()
	_, _, err := st.ProposeResolution(tctx(other), a.AttemptID, py03Submitted(), "ops-x")
	require.ErrorIs(t, err, domain.ErrAttemptNotFound)
	_, err = st.ConfirmResolution(tctx(other), a.AttemptID, p.ProposalID, py03Reviewer, "c")
	require.ErrorIs(t, err, domain.ErrAttemptNotFound)
	_, err = st.DeclineResolution(tctx(other), a.AttemptID, p.ProposalID, py03Reviewer, "x")
	require.ErrorIs(t, err, domain.ErrAttemptNotFound)
	list, err := st.ListResolutionProposals(tctx(other), a.AttemptID)
	require.NoError(t, err)
	assert.Empty(t, list)
	assert.Equal(t, domain.StatusPendingUnknown, py03Status(t, st, tenant, a.AttemptID))
}

// Migration 000011 rolls back and re-applies, and re-applying succeeds over attempts resolved before it
// existed (no evidence, NOT VALID). Done inside a rolled-back transaction so the shared schema is untouched.
func TestPY03_MigrationRollsBackAndReappliesOverLegacyResolutions(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	up, err := os.ReadFile("../../deployments/migrations/000011_ambiguous_resolution_evidence.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../deployments/migrations/000011_ambiguous_resolution_evidence.down.sql")
	require.NoError(t, err)

	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err, "down")
	var cols int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'payment_initiation_attempts'
		AND column_name IN ('resolution_evidence_ref', 'resolved_by_principal_id')`).Scan(&cols))
	require.Equal(t, 0, cols)

	// A resolution as the code before PY-03 wrote it: no evidence, no resolver.
	_, err = tx.Exec(ctx, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
		ambiguous_resolution_note = 'legacy' WHERE attempt_id = $1`, a.AttemptID)
	require.NoError(t, err)

	_, err = tx.Exec(ctx, string(up))
	require.NoError(t, err, "up must not fail over legacy resolutions")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'payment_initiation_attempts'
		AND column_name IN ('resolution_evidence_ref', 'resolved_by_principal_id')`).Scan(&cols))
	require.Equal(t, 2, cols)
	var validated int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname IN
		('payment_attempts_resolution_has_evidence', 'payment_attempts_resolver_not_creator') AND NOT convalidated`).Scan(&validated))
	assert.Equal(t, 2, validated, "both checks are NOT VALID: legacy rows kept, new writes checked")
}

// Migration 000012: down is refused while proposals exist; with them cleared it drops the review and up re-applies over
// attempts resolved by one person before it (NOT VALID). Inside a rolled-back transaction.
func TestPY03_Migration000012DownAndUp(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	up, err := os.ReadFile("../../deployments/migrations/000012_ambiguous_resolution_review.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../deployments/migrations/000012_ambiguous_resolution_review.down.sql")
	require.NoError(t, err)
	ctx := context.Background()
	err = py03Raw(t, tenant, string(down))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "000012 down refused")

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
		ALTER TABLE payment_initiation_attempts DROP CONSTRAINT payment_attempts_resolution_reviewed;
		ALTER TABLE payment_initiation_attempts DISABLE TRIGGER USER;
		UPDATE payment_initiation_attempts SET resolution_proposal_id = NULL WHERE resolution_proposal_id IS NOT NULL;
		ALTER TABLE payment_initiation_attempts ENABLE TRIGGER USER;
		ALTER TABLE ambiguous_resolution_proposals DISABLE TRIGGER USER;
		DELETE FROM ambiguous_resolution_proposals;`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err, "down")
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'payment_initiation_attempts'
		AND column_name IN ('resolution_proposal_id', 'resolution_confirmed_by_principal_id')`).Scan(&n))
	require.Equal(t, 0, n)
	// A resolution as the code before P1 wrote it: one person, no proposal.
	_, err = tx.Exec(ctx, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
		resolution_evidence_ref = 'e', resolved_by_principal_id = 'ops-legacy' WHERE attempt_id = $1`, a.AttemptID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(up))
	require.NoError(t, err, "up must not fail over one-person resolutions")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname = 'payment_attempts_resolution_reviewed' AND NOT convalidated`).Scan(&n))
	assert.Equal(t, 1, n, "NOT VALID: legacy resolutions kept, new ones checked")
}

// Recovery: the confirmation, its history row and its outcome event are one transaction. If the event cannot be written
// (here a trigger refuses this attempt's outbox row), nothing of the confirmation survives: the proposal stays under
// review and the attempt unknown. Once the fault is gone the same confirmation succeeds and publishes once.
func TestPY03_AFailedEventWriteRollsTheConfirmationBack(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	p := py03Propose(t, st, tenant, a.AttemptID, py03Proposer, py03Submitted())
	ctx := context.Background()

	_, err := testPool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION py03_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+a.AttemptID+`' THEN RAISE EXCEPTION 'py03: outbox unavailable'; END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER py03_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION py03_fail_outbox();`)
	require.NoError(t, err)
	dropped := false
	drop := func() {
		if !dropped {
			_, err := testPool.Exec(ctx, `DROP TRIGGER IF EXISTS py03_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS py03_fail_outbox();`)
			require.NoError(t, err)
			dropped = true
		}
	}
	t.Cleanup(drop)

	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "corr")
	require.ErrorIs(t, err, domain.ErrStoreUnavailable)
	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, domain.StatusPendingUnknown, cur.Status)
	assert.Nil(t, cur.ResolvedAt)
	list, err := st.ListResolutionProposals(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, domain.ProposalPendingReview, list[0].Status, "the proposal is still under review")
	evs, err := st.ListEvents(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	for _, e := range evs {
		assert.NotEqual(t, domain.EventAmbiguousResolved, e.EventType, "no history row for a confirmation that did not happen")
	}

	drop()
	_, err = st.ConfirmResolution(tctx(tenant), a.AttemptID, p.ProposalID, py03Reviewer, "corr")
	require.NoError(t, err)
	assert.Equal(t, 1, outboxCount(t, tenant, a.AttemptID, ".submitted"))
}
