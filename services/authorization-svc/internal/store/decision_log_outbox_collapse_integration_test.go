package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/domain"
	"zoiko.io/authorization-svc/internal/ledger"
	"zoiko.io/authorization-svc/internal/store"
)

// 000051 (16 Dec 2026, walkthrough step 11) on a real database (AUTHZ_IT_DSN):
// identical refusals inside one collapse bucket are queued as ONE ledger record
// that counts them; anything else is queued one record per decision, as before.

type queued struct {
	DecisionID string
	Record     map[string]any
	NextAt     time.Time
}

// outboxFor lists tenant's decision_log_outbox rows, oldest first.
func outboxFor(t *testing.T, pool *pgxpool.Pool, tenant string) []queued {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT decision_id, record, next_attempt_at FROM decision_log_outbox WHERE tenant_id = $1 ORDER BY created_at, decision_id`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []queued
	for rows.Next() {
		var q queued
		var raw []byte
		if err := rows.Scan(&q.DecisionID, &raw, &q.NextAt); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &q.Record); err != nil {
			t.Fatal(err)
		}
		out = append(out, q)
	}
	return out
}

func refuse(t *testing.T, s *store.PgStore, tenant, principal, action, decision string) string {
	t.Helper()
	d, err := s.RecordAccessDecision(context.Background(), domain.RecordAccessDecisionParams{
		PrincipalID: principal, LegalEntityID: itEntity, ActionType: action,
		Outcome: domain.OutcomeDenied, Basis: "no_grant", CorrelationID: "it-collapse", TenantID: tenant,
		Decision: decision, ReasonCodes: []string{"NO_MATCHING_GRANT"},
	})
	if err != nil {
		t.Fatalf("record %s: %v", action, err)
	}
	return d.AccessDecisionID
}

func evalOf(q queued) map[string]any {
	m, _ := q.Record["evaluation_context"].(map[string]any)
	return m
}

func TestCollapse_IdenticalDenialsInOneBucketAreOneLedgerRecord(t *testing.T) {
	pool := outboxPool(t)
	s := store.New(pool, zap.NewNop())
	s.SetDecisionLedger(ledger.Builder("svc-authorization", ""))
	// A day-long bucket keeps the three refusals in one bucket however the
	// test is timed.
	s.SetDenyCollapseWindow(24 * time.Hour)
	tenant := uuid.NewString()

	first := refuse(t, s, tenant, "p-collapse", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny)
	refuse(t, s, tenant, "p-collapse", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny)
	third := refuse(t, s, tenant, "p-collapse", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny)

	rows := outboxFor(t, pool, tenant)
	if len(rows) != 1 {
		t.Fatalf("%d outbox rows, want 1 for three identical refusals", len(rows))
	}
	r := rows[0]
	if r.DecisionID != first {
		t.Errorf("record id %s, want the first refusal %s", r.DecisionID, first)
	}
	ev := evalOf(r)
	if ev["attempts"] != float64(3) {
		t.Errorf("attempts %v, want 3", ev["attempts"])
	}
	if ev["last_access_decision_id"] != third {
		t.Errorf("last_access_decision_id %v, want %s", ev["last_access_decision_id"], third)
	}
	if ev["last_attempt_at"] == nil {
		t.Error("last_attempt_at missing")
	}
	if got := r.Record["title"]; got != "Access denied: GOVERNANCE_DECISION_READ (3 attempts)" {
		t.Errorf("title %q", got)
	}
	// Held until its bucket closes, so later refusals can still join it.
	if !r.NextAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("next_attempt_at %s is not held to the end of the bucket", r.NextAt)
	}
}

func TestCollapse_OnlyIdenticalDenialsShareARecord(t *testing.T) {
	pool := outboxPool(t)
	s := store.New(pool, zap.NewNop())
	s.SetDecisionLedger(ledger.Builder("svc-authorization", ""))
	s.SetDenyCollapseWindow(24 * time.Hour)
	tenant := uuid.NewString()

	refuse(t, s, tenant, "p-a", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny)
	refuse(t, s, tenant, "p-a", "GOVERNANCE_EVIDENCE_SEAL", domain.CanonicalDecisionDeny) // other action
	refuse(t, s, tenant, "p-b", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny) // other person
	// REQUIRE_APPROVAL is never merged: each is a request someone must act on.
	refuse(t, s, tenant, "p-a", "PAYMENT_RELEASE", domain.CanonicalDecisionRequireApproval)
	refuse(t, s, tenant, "p-a", "PAYMENT_RELEASE", domain.CanonicalDecisionRequireApproval)

	rows := outboxFor(t, pool, tenant)
	if len(rows) != 5 {
		t.Fatalf("%d outbox rows, want 5", len(rows))
	}
	for _, r := range rows {
		if _, merged := evalOf(r)["last_access_decision_id"]; merged {
			t.Errorf("%s was merged: %v", r.DecisionID, r.Record["title"])
		}
		if r.Record["outcome"] == domain.CanonicalDecisionRequireApproval && evalOf(r)["attempts"] != nil {
			t.Errorf("REQUIRE_APPROVAL %s carries an attempt count", r.DecisionID)
		}
	}
}

func TestCollapse_OffQueuesEveryDenial(t *testing.T) {
	pool := outboxPool(t)
	s := store.New(pool, zap.NewNop())
	s.SetDecisionLedger(ledger.Builder("svc-authorization", ""))
	tenant := uuid.NewString()

	for i := 0; i < 3; i++ {
		refuse(t, s, tenant, "p-off", "GOVERNANCE_DECISION_READ", domain.CanonicalDecisionDeny)
	}
	rows := outboxFor(t, pool, tenant)
	if len(rows) != 3 {
		t.Fatalf("%d outbox rows with collapsing off, want 3", len(rows))
	}
	if evalOf(rows[0])["attempts"] != nil {
		t.Error("an uncollapsed record carries an attempt count")
	}
}
