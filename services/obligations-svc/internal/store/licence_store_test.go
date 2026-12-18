package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/store"
)

func licenceParams(key, hash string) domain.RecordLicenceParams {
	renewal, grace := -90, 30
	d := 103
	return domain.RecordLicenceParams{LegalEntityID: feedEntityID, JurisdictionCode: "GB", LicenceCode: "TRADE", IssueDate: "2026-04-01", AsOf: "2026-09-18",
		Answer: domain.LicenceAnswer{DecisionID: "dec-7", Outcome: domain.LicenceOutcomeEvaluated, Status: "RENEWAL_WINDOW", ValidUntil: "2027-03-31",
			RenewalWindowOpens: "2026-12-31", GraceEndsOn: "2027-04-30", DaysToExpiry: &d, EvidenceRequired: []string{"licence_copy"},
			Explanation: []string{"term 12 months"}, PackRef: "gb", PackVersion: "1.2.0", PackVersionID: "pv-1", RuleID: "r-9", RuleContentDigest: "sha256:abc",
			Raw: json.RawMessage(`{"decision_id":"dec-7"}`)},
		RenewalOffsetDays: &renewal, GraceOffsetDays: &grace, Request: json.RawMessage(`{"jurisdiction":"GB"}`),
		IdempotencyKey: key, RequestHash: hash, CorrelationID: "corr-1", Actor: "user-1"}
}

func TestLicenceEvaluations_RecordReplayAndProvenance(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()

	e, created, err := s.RecordLicenceEvaluation(ctx, testTenantID, licenceParams("k-1", "h-1"))
	if err != nil || !created {
		t.Fatalf("record: %v created=%v", err, created)
	}
	if e.Outcome != domain.LicenceOutcomeEvaluated || e.ValidUntil == nil || *e.ValidUntil != "2027-03-31" || e.RenewalOffsetDays == nil || *e.RenewalOffsetDays != -90 ||
		e.DecisionID == nil || *e.DecisionID != "dec-7" || e.PackVersionID == nil || *e.PackVersionID != "pv-1" || e.RuleContentDigest == nil || len(e.DerivedMilestones) != 2 {
		t.Fatalf("provenance not kept: %+v", e)
	}
	if len(e.EvidenceRequired) != 1 || e.EvidenceRequired[0] != "licence_copy" {
		t.Fatalf("evidence: %+v", e.EvidenceRequired)
	}

	// the same key and request replays the stored row and adds no second event
	again, created, err := s.RecordLicenceEvaluation(ctx, testTenantID, licenceParams("k-1", "h-1"))
	if err != nil || created || again.EvaluationID != e.EvaluationID {
		t.Fatalf("replay: %v created=%v", err, created)
	}
	if _, _, err := s.RecordLicenceEvaluation(ctx, testTenantID, licenceParams("k-1", "h-OTHER")); !errors.Is(err, store.ErrLicenceKeyConflict) {
		t.Fatalf("a reused key with another request must conflict: %v", err)
	}
	if got, err := s.FindLicenceEvaluationByKey(ctx, testTenantID, "k-1", "h-1"); err != nil || got == nil || got.EvaluationID != e.EvaluationID {
		t.Fatalf("find by key: %+v %v", got, err)
	}
	if got, err := s.FindLicenceEvaluationByKey(ctx, testTenantID, "missing", "h"); err != nil || got != nil {
		t.Fatalf("an unknown key finds nothing: %+v %v", got, err)
	}

	// exactly one outbox event, with the canonical type beside the legacy one
	var n int
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT count(*), max(event_payload::text)::bytea FROM event_outbox WHERE event_type = 'obligation.licence.evaluated'`).Scan(&n, &raw); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected one outbox event, got %d", n)
	}
	var env map[string]any
	_ = json.Unmarshal(raw, &env)
	if env["type"] != "com.zoikosuite.legal.licence-evaluation.recorded" || env["event_type"] != "obligation.licence.evaluated" {
		t.Fatalf("envelope: %v", env)
	}

	// append-only
	if _, err := pool.Exec(ctx, `UPDATE licence_evaluations SET licence_code = 'X'`); err == nil {
		t.Fatal("a recorded evaluation must not be edited")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM licence_evaluations`); err == nil {
		t.Fatal("a recorded evaluation must not be deleted")
	}
}

func TestLicenceEvaluations_RefusalIsRecordedWithoutDates(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()

	p := licenceParams("k-gap", "h")
	p.Answer = domain.LicenceAnswer{DecisionID: "dec-8", Outcome: "NO_RULE"}
	p.RenewalOffsetDays, p.GraceOffsetDays = nil, nil
	e, _, err := s.RecordLicenceEvaluation(ctx, testTenantID, p)
	if err != nil || e.Outcome != "NO_RULE" || e.ValidUntil != nil || e.LicenceStatus != nil || len(e.DerivedMilestones) != 0 {
		t.Fatalf("gap row: %+v %v", e, err)
	}
	// the schema refuses an evaluated row without a window, and a renewal offset after expiry
	bad := licenceParams("k-bad", "h")
	bad.Answer.ValidUntil = ""
	if _, _, err := s.RecordLicenceEvaluation(ctx, testTenantID, bad); err == nil {
		t.Fatal("LICENCE_EVALUATED without valid_until must be refused by the schema")
	}
	pos := 5
	bad = licenceParams("k-bad2", "h")
	bad.RenewalOffsetDays = &pos
	if _, _, err := s.RecordLicenceEvaluation(ctx, testTenantID, bad); err == nil {
		t.Fatal("a positive renewal offset must be refused by the schema")
	}
}

func TestLicenceEvaluations_TenantIsolationAndList(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(rlsPool(t, pool), zap.NewNop())
	ctx := context.Background()

	e, _, err := s.RecordLicenceEvaluation(ctx, testTenantID, licenceParams("k-1", "h-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLicenceEvaluation(ctx, otherTenantID, e.EvaluationID); !errors.Is(err, domain.ErrLicenceEvaluationNotFound) {
		t.Fatalf("another tenant must not read it: %v", err)
	}
	if got, err := s.GetLicenceEvaluation(ctx, testTenantID, e.EvaluationID); err != nil || got.LicenceCode != "TRADE" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if list, _ := s.ListLicenceEvaluations(ctx, otherTenantID, feedEntityID, "", 10); len(list) != 0 {
		t.Fatalf("another tenant lists nothing: %d", len(list))
	}
	if list, err := s.ListLicenceEvaluations(ctx, testTenantID, feedEntityID, "TRADE", 10); err != nil || len(list) != 1 {
		t.Fatalf("list: %d %v", len(list), err)
	}
	if list, _ := s.ListLicenceEvaluations(ctx, testTenantID, feedEntityID, "OTHER", 10); len(list) != 0 {
		t.Fatal("the licence_code filter must apply")
	}
	// the same idempotency key in another tenant is independent
	if _, created, err := s.RecordLicenceEvaluation(ctx, otherTenantID, licenceParams("k-1", "h-1")); err != nil || !created {
		t.Fatalf("keys are per tenant: %v created=%v", err, created)
	}
}
