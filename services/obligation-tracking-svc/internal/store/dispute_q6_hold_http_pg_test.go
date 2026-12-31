package store_test

// Q6/B9 end to end over HTTP with a hold source that DOES answer (the sibling dispute_q6_http_pg_test.go has none
// configured). The hold source is a test double behind the retention.Checker interface the handler consults.

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/handler"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
	"zoiko.io/obligation-tracking-svc/internal/retention"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// q6HoldSource answers every hold check with a fixed answer and records the legal entities it was asked about.
type q6HoldSource struct {
	answer string
	mu     sync.Mutex
	asked  []string
}

var _ retention.Checker = (*q6HoldSource)(nil)

func (c *q6HoldSource) Check(_ context.Context, _, _, _, legalEntityID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, legalEntityID)
	return c.answer
}

func (c *q6HoldSource) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.asked)
}

func q6HoldRouter(s *store.PgStore, hc retention.Checker) http.Handler {
	h := handler.New(s, &q6HTTPAuthz{}, zap.NewNop()).WithDisputes(s).WithContainmentGuard(q6HTTPGuard{}).WithHoldChecker(hc)
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	handler.RegisterRoutes(r, h)
	return r
}

// A hold source that says HELD or NOT_HELD lets the withdrawal complete directly: 200, case WITHDRAWN, no review row, no
// review event, one obligation.dispute_withdrawn event, and a later resolve has nothing to void.
func TestQ6_HTTP_HoldSourceAnswers_WithdrawalCompletesDirectly_NothingToVoid(t *testing.T) {
	for _, answer := range []string{domain.HoldCheckNotHeld, domain.HoldCheckHeld} {
		t.Run(answer, func(t *testing.T) {
			pool := openTestPool(t)
			s := store.NewPgStore(pool)
			tenant := "tenant-q6-hold-direct-" + answer
			hc := &q6HoldSource{answer: answer}
			h := q6HoldRouter(s, hc)
			o := activeObligation(t, s, tenantCtx(tenant), tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})

			code, body := q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligations/"+o.ObligationID+"/disputes", raiseReq())
			if code != http.StatusCreated {
				t.Fatalf("raise: %d %v", code, body)
			}
			disputeID, _ := body["dispute_id"].(string)

			code, body = q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "settled"})
			if code != http.StatusOK {
				t.Fatalf("withdraw with hold answer %s: %d %v, want 200", answer, code, body)
			}
			if body["code"] == "withdrawal_review_pending" || body["withdrawal_review"] != nil {
				t.Fatalf("a review was queued for a conclusive hold answer: %v", body)
			}
			if body["status"] != string(domain.DisputeWithdrawn) {
				t.Fatalf("response status = %v, want WITHDRAWN", body["status"])
			}
			if hc.calls() != 1 {
				t.Fatalf("hold source consulted %d times, want 1", hc.calls())
			}
			if hc.asked[0] != "le-us" {
				t.Fatalf("hold source asked about %q, want the dispute's legal entity le-us", hc.asked[0])
			}

			var status, check, outcome string
			if err := pool.QueryRow(context.Background(), `SELECT status, withdrawal_legal_hold_check, outcome_code FROM obligation_disputes WHERE dispute_id=$1`, disputeID).Scan(&status, &check, &outcome); err != nil {
				t.Fatal(err)
			}
			if status != "WITHDRAWN" || check != answer || outcome != "WITHDRAWN" {
				t.Fatalf("case = %s / hold check %s / outcome %s, want WITHDRAWN / %s / WITHDRAWN", status, check, outcome, answer)
			}
			if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_withdrawal_reviews WHERE dispute_id=$1`, disputeID); n != 0 {
				t.Fatalf("%d review rows for a directly completed withdrawal, want 0", n)
			}
			evCount := func(typ string) int {
				return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND event_type=$2`, tenant, typ)
			}
			if n := evCount("obligation.dispute_withdrawn"); n != 1 {
				t.Fatalf("obligation.dispute_withdrawn events = %d, want 1", n)
			}
			for _, typ := range []string{store.EventDisputeWithdrawalReviewRequest, store.EventDisputeWithdrawalReviewVoided} {
				if n := evCount(typ); n != 0 {
					t.Fatalf("%s events = %d, want 0", typ, n)
				}
			}
			var last string
			if err := pool.QueryRow(context.Background(), `SELECT from_status||'>'||to_status FROM obligation_dispute_events WHERE dispute_id=$1 ORDER BY seq DESC LIMIT 1`, disputeID).Scan(&last); err != nil {
				t.Fatal(err)
			}
			if last != "OPEN>WITHDRAWN" {
				t.Fatalf("last history row = %s, want OPEN>WITHDRAWN", last)
			}

			// nothing for a later resolve to void: the closed case cannot be resolved, and no review row or void event appears.
			snapshot := q6HoldSnapshot(t, pool, disputeID)
			events := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1`, tenant)
			history := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, disputeID)
			code, body = q6HTTPCall(t, h, tenant, "bob", "", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/resolve", resolveWith(domain.OutcomeRejected))
			if code < 400 {
				t.Fatalf("resolve of a withdrawn case: %d %v, want a refusal", code, body)
			}
			if q6HoldSnapshot(t, pool, disputeID) != snapshot ||
				scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1`, tenant) != events ||
				scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, disputeID) != history {
				t.Fatal("the refused resolve changed the case, the history or the outbox")
			}
			if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_withdrawal_reviews WHERE dispute_id=$1`, disputeID); n != 0 {
				t.Fatalf("%d review rows after the refused resolve, want 0", n)
			}
		})
	}
}

// A hold source that cannot answer (UNAVAILABLE) queues the withdrawal for review (202, case stays OPEN); resolving the
// case then voids that review and deciding it is 409 withdrawal_review_voided. A hold source that says HELD never queues
// a review (see the test above): the code treats a hold as recorded, not as a bar.
func TestQ6_HTTP_HoldSourceUnavailable_QueuesReview_ResolveVoids(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	tenant := "tenant-q6-hold-unavailable"
	hc := &q6HoldSource{answer: domain.HoldCheckUnavailable}
	h := q6HoldRouter(s, hc)
	o := activeObligation(t, s, tenantCtx(tenant), tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})

	code, body := q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligations/"+o.ObligationID+"/disputes", raiseReq())
	if code != http.StatusCreated {
		t.Fatalf("raise: %d %v", code, body)
	}
	disputeID, _ := body["dispute_id"].(string)

	code, body = q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "settled"})
	if code != http.StatusAccepted || body["code"] != "withdrawal_review_pending" {
		t.Fatalf("withdraw with hold answer UNAVAILABLE: %d %v, want 202 withdrawal_review_pending", code, body)
	}
	rvMap, _ := body["withdrawal_review"].(map[string]any)
	reviewID, _ := rvMap["review_id"].(string)
	if reviewID == "" {
		t.Fatalf("no review id: %v", body)
	}
	var rvStatus, atRequest, dStatus, dCheck string
	if err := pool.QueryRow(context.Background(), `SELECT status, hold_check_at_request FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1`, reviewID).Scan(&rvStatus, &atRequest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT status, COALESCE(withdrawal_legal_hold_check,'') FROM obligation_disputes WHERE dispute_id=$1`, disputeID).Scan(&dStatus, &dCheck); err != nil {
		t.Fatal(err)
	}
	if rvStatus != "PENDING" || atRequest != "UNAVAILABLE" || dStatus != "OPEN" || dCheck != "" {
		t.Fatalf("review %s (hold at request %s), case %s (hold check %q): want PENDING / UNAVAILABLE / OPEN / empty", rvStatus, atRequest, dStatus, dCheck)
	}
	evCount := func(typ string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND event_type=$2`, tenant, typ)
	}
	if evCount(store.EventDisputeWithdrawalReviewRequest) != 1 || evCount("obligation.dispute_withdrawn") != 0 {
		t.Fatalf("events: review_requested=%d (want 1), dispute_withdrawn=%d (want 0)", evCount(store.EventDisputeWithdrawalReviewRequest), evCount("obligation.dispute_withdrawn"))
	}

	if code, body = q6HTTPCall(t, h, tenant, "bob", "", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/start-review", domain.StartDisputeReviewRequest{}); code != http.StatusOK {
		t.Fatalf("start-review: %d %v", code, body)
	}
	if code, body = q6HTTPCall(t, h, tenant, "bob", "", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/resolve", resolveWith(domain.OutcomeRejected)); code != http.StatusOK {
		t.Fatalf("resolve: %d %v", code, body)
	}
	if st := q6HTTPReviewStatus(t, pool, reviewID); st != "VOIDED" {
		t.Fatalf("review after resolve = %s, want VOIDED", st)
	}
	if evCount(store.EventDisputeWithdrawalReviewVoided) != 1 {
		t.Fatalf("voided events = %d, want 1", evCount(store.EventDisputeWithdrawalReviewVoided))
	}
	snapshot := q6HTTPSnapshot(t, pool, reviewID, disputeID)
	for _, verb := range []string{"approve", "decline"} {
		path := "/v1/obligation-disputes/" + disputeID + "/withdrawal-reviews/" + reviewID + "/" + verb
		code, body = q6HTTPCall(t, h, tenant, "carol", "subject-carol", http.MethodPost, path, domain.DecideWithdrawalReviewRequest{Note: "second look"})
		if code != http.StatusConflict || body["code"] != "withdrawal_review_voided" {
			t.Fatalf("%s a voided review: %d %v, want 409 withdrawal_review_voided", verb, code, body)
		}
	}
	if got := q6HTTPSnapshot(t, pool, reviewID, disputeID); got != snapshot {
		t.Fatalf("voided review / case changed after the refused decisions:\nbefore %s\nafter  %s", snapshot, got)
	}
}

func q6HoldSnapshot(t *testing.T, pool *pgxpool.Pool, disputeID string) string {
	t.Helper()
	var d string
	if err := pool.QueryRow(context.Background(), `SELECT row_to_json(x)::text FROM obligation_disputes x WHERE dispute_id=$1`, disputeID).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}
