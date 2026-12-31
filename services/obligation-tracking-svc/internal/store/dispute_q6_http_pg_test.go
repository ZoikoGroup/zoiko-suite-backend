package store_test

// Q6 end to end over HTTP: the real chi router and handlers on top of the real PgStore (Postgres, FORCE RLS). The handler
// package's own tests use fakes, so the whole chain (raise -> withdrawal queued -> case resolved voids the review -> decide
// is 409 withdrawal_review_voided) is proved here, in the store package's pg-test style. It lives in package store_test, which
// may import the handler (handler imports store, not the other way round).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/handler"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

type q6HTTPGuard struct{}

func (q6HTTPGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

// q6HTTPAuthz records every (principal, action) it is asked about; a principal listed in denyAction[action] is refused.
type q6HTTPAuthz struct {
	mu    sync.Mutex
	asked []string
	deny  map[string]bool // "principal|action"
}

func (a *q6HTTPAuthz) CheckAllowed(_ context.Context, principal, _, action string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, principal+"|"+action)
	if a.deny[principal+"|"+action] {
		return authz.ErrAuthorizationDenied
	}
	return nil
}

func (a *q6HTTPAuthz) saw(principal, action string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.asked {
		if s == principal+"|"+action {
			return true
		}
	}
	return false
}

func q6HTTPRouter(s *store.PgStore, az handler.AuthZClient, split bool) http.Handler {
	h := handler.New(s, az, zap.NewNop()).WithDisputes(s).WithContainmentGuard(q6HTTPGuard{}).WithSplitActions(split)
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	handler.RegisterRoutes(r, h)
	return r
}

func q6HTTPCall(t *testing.T, h http.Handler, tenant, principal, onBehalf, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", tenant)
	req.Header.Set("X-Principal-Id", principal)
	req.Header.Set("X-Correlation-ID", "corr-http-"+principal)
	if onBehalf != "" {
		req.Header.Set("X-On-Behalf-Of", onBehalf)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

func TestQ6_HTTP_DecideAfterDisputeResolved_Is409Voided_AndNothingChanges(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "legacy_actions"
		wantAction := "OBLIGATION_DISPUTE_WITHDRAW"
		if split {
			name = "split_actions"
			wantAction = "OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE"
		}
		t.Run(name, func(t *testing.T) {
			pool := openTestPool(t)
			s := store.NewPgStore(pool)
			tenant := "tenant-q6-http-legacy"
			if split {
				tenant = "tenant-q6-http-split"
			}
			az := &q6HTTPAuthz{}
			h := q6HTTPRouter(s, az, split)

			o := activeObligation(t, s, tenantCtx(tenant), tenant, "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})

			// 1. dispute raised (alice)
			code, body := q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligations/"+o.ObligationID+"/disputes", raiseReq())
			if code != http.StatusCreated {
				t.Fatalf("raise: %d %v", code, body)
			}
			disputeID, _ := body["dispute_id"].(string)
			if disputeID == "" {
				t.Fatalf("raise returned no dispute_id: %v", body)
			}

			// 2. withdrawal requested: no hold source is configured, so it is queued for review (202), not completed.
			code, body = q6HTTPCall(t, h, tenant, "alice", "subject-alice", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "settled"})
			if code != http.StatusAccepted || body["code"] != "withdrawal_review_pending" {
				t.Fatalf("withdraw: %d %v", code, body)
			}
			rvMap, _ := body["withdrawal_review"].(map[string]any)
			reviewID, _ := rvMap["review_id"].(string)
			if reviewID == "" {
				t.Fatalf("no review id: %v", body)
			}
			if st := q6HTTPReviewStatus(t, pool, reviewID); st != "PENDING" {
				t.Fatalf("review before resolve = %s", st)
			}

			// 3. case moves to review and is resolved (bob) -> the pending review is voided in the same transaction.
			if code, body = q6HTTPCall(t, h, tenant, "bob", "", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/start-review", domain.StartDisputeReviewRequest{}); code != http.StatusOK {
				t.Fatalf("start-review: %d %v", code, body)
			}
			if code, body = q6HTTPCall(t, h, tenant, "bob", "", http.MethodPost, "/v1/obligation-disputes/"+disputeID+"/resolve", resolveWith(domain.OutcomeRejected)); code != http.StatusOK {
				t.Fatalf("resolve: %d %v", code, body)
			}
			if st := q6HTTPReviewStatus(t, pool, reviewID); st != "VOIDED" {
				t.Fatalf("review after resolve = %s, want VOIDED", st)
			}
			snapshot := q6HTTPSnapshot(t, pool, reviewID, disputeID)
			events := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1`, tenant)
			history := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, disputeID)

			// 4. deciding the voided review, approve and decline, is 409 withdrawal_review_voided. carol is independent of alice/bob.
			for _, verb := range []string{"approve", "decline"} {
				path := "/v1/obligation-disputes/" + disputeID + "/withdrawal-reviews/" + reviewID + "/" + verb
				code, body = q6HTTPCall(t, h, tenant, "carol", "subject-carol", http.MethodPost, path, domain.DecideWithdrawalReviewRequest{Note: "second look"})
				if code != http.StatusConflict || body["code"] != "withdrawal_review_voided" {
					t.Fatalf("%s a voided review: %d %v, want 409 withdrawal_review_voided", verb, code, body)
				}
			}

			// the decide route asked the authorization service for the action the code currently gates.
			var gate string
			az.mu.Lock()
			for _, a := range az.asked {
				if strings.HasPrefix(a, "carol|") {
					gate = strings.TrimPrefix(a, "carol|")
				}
			}
			az.mu.Unlock()
			if gate == "" {
				t.Fatal("authorization was never consulted for the decide route")
			}
			if gate != wantAction {
				t.Fatalf("decide gate = %q, want exactly %q", gate, wantAction)
			}
			// approve and decline were each gated by exactly that action.
			az.mu.Lock()
			var carolAsks []string
			for _, a := range az.asked {
				if strings.HasPrefix(a, "carol|") {
					carolAsks = append(carolAsks, a)
				}
			}
			az.mu.Unlock()
			if len(carolAsks) != 2 || carolAsks[0] != "carol|"+wantAction || carolAsks[1] != "carol|"+wantAction {
				t.Fatalf("approve/decline authorization asks = %v, want two of carol|%s", carolAsks, wantAction)
			}

			// 5. nothing changed on the voided review, the case, the audit trail or the outbox.
			if got := q6HTTPSnapshot(t, pool, reviewID, disputeID); got != snapshot {
				t.Fatalf("voided review / case changed after the refused decisions:\nbefore %s\nafter  %s", snapshot, got)
			}
			if n := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE tenant_id=$1`, tenant); n != events {
				t.Fatalf("outbox events %d -> %d: a refused decision emitted an event", events, n)
			}
			if n := scalarInt(t, pool, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, disputeID); n != history {
				t.Fatalf("dispute history %d -> %d: a refused decision wrote history", history, n)
			}

			// 6. the gate is real: a principal refused for that action gets 403 before the review is even looked at.
			az.mu.Lock()
			az.deny = map[string]bool{"dave|" + gate: true}
			az.mu.Unlock()
			path := "/v1/obligation-disputes/" + disputeID + "/withdrawal-reviews/" + reviewID + "/approve"
			if code, body = q6HTTPCall(t, h, tenant, "dave", "subject-dave", http.MethodPost, path, domain.DecideWithdrawalReviewRequest{Note: "n"}); code != http.StatusForbidden {
				t.Fatalf("unauthorised decide: %d %v, want 403", code, body)
			}
			if !az.saw("dave", gate) {
				t.Fatalf("dave was not checked against %s", gate)
			}
		})
	}
}

func q6HTTPReviewStatus(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var st string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM obligation_dispute_withdrawal_reviews WHERE review_id=$1`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// q6HTTPSnapshot is the whole voided review row and the case's status and version, as text, for a before/after comparison.
func q6HTTPSnapshot(t *testing.T, pool *pgxpool.Pool, reviewID, disputeID string) string {
	t.Helper()
	var rv, d string
	if err := pool.QueryRow(context.Background(), `SELECT row_to_json(r)::text FROM obligation_dispute_withdrawal_reviews r WHERE review_id=$1`, reviewID).Scan(&rv); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT row_to_json(x)::text FROM (SELECT status, row_version, withdrawal_legal_hold_check FROM obligation_disputes WHERE dispute_id=$1) x`, disputeID).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return rv + d
}
