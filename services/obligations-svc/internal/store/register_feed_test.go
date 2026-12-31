package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/store"
)

const feedDef = "dddddddd-0000-0000-0000-000000000001"
const feedEntityID = "eeeeeeee-0000-0000-0000-000000000001"

func feedRuleReq() domain.CreateFeedRuleRequest {
	return domain.CreateFeedRuleRequest{SourceService: "filing-tracker-svc", EventType: "permit.issued", JurisdictionCode: "*",
		AnchorPath: "payload.permit.issued_on", AnchorKind: "EVENT_DATE", RuleObligationCode: "PERMIT_RENEWAL",
		ObligationDefinitionID: feedDef, ClockClass: "REGULATORY", Reason: "content owner mapping"}
}

func feedRow(tenant, eventID, ruleID, outcome string) domain.FeedIntake {
	return domain.FeedIntake{TenantID: tenant, SourceEventID: eventID, SourceService: "filing-tracker-svc", EventType: "permit.issued",
		SourceObjectType: "permit", SourceObjectID: "prm-1", LegalEntityID: feedEntityID, JurisdictionCode: "GB", RuleID: ruleID, Outcome: outcome,
		Detail: map[string]any{"why": "test"}, Event: json.RawMessage(`{"event_id":"` + eventID + `"}`), EventTime: time.Now().UTC()}
}

func TestRegisterFeed_RulesAreAppendOnlyExceptRetirement(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()

	rule, err := s.CreateFeedRule(ctx, testTenantID, feedRuleReq(), "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE register_feed_rules SET rule_obligation_code = 'OTHER' WHERE rule_id = $1`, rule.RuleID); err == nil {
		t.Fatal("a rule must not be edited; add a new one")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM register_feed_rules WHERE rule_id = $1`, rule.RuleID); err == nil {
		t.Fatal("a rule must not be deleted")
	}
	bad := feedRuleReq()
	bad.AnchorKind = "DUE_DATE"
	if _, err := s.CreateFeedRule(ctx, testTenantID, bad, "admin-1"); err == nil {
		t.Fatal("an anchor that is not a calculation fact must be refused by the schema")
	}
	got, err := s.FeedRulesForEvent(ctx, testTenantID, "filing-tracker-svc", "permit.issued")
	if err != nil || len(got) != 1 {
		t.Fatalf("active rules: %+v %v", got, err)
	}
	retired, err := s.RetireFeedRule(ctx, testTenantID, rule.RuleID, "admin-2", "superseded by a certified rule")
	if err != nil || retired.RetiredAt == nil {
		t.Fatalf("retire: %+v %v", retired, err)
	}
	if _, err := s.RetireFeedRule(ctx, testTenantID, rule.RuleID, "admin-2", "again"); !errors.Is(err, store.ErrFeedRuleRetired) {
		t.Fatalf("a retired rule is final: %v", err)
	}
	if got, _ := s.FeedRulesForEvent(ctx, testTenantID, "filing-tracker-svc", "permit.issued"); len(got) != 0 {
		t.Fatal("a retired rule no longer matches events")
	}
	if all, _ := s.ListFeedRules(ctx, testTenantID, "", true); len(all) != 1 {
		t.Fatalf("history keeps the retired rule: %d", len(all))
	}
	if _, err := s.RetireFeedRule(ctx, otherTenantID, rule.RuleID, "x", "y"); !errors.Is(err, store.ErrFeedRuleNotFound) {
		t.Fatalf("another tenant cannot retire it: %v", err)
	}
}

func TestRegisterFeed_IntakeIsIdempotentFinalOnceStartedAndKeepsItsAttempts(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()
	rule, _ := s.CreateFeedRule(ctx, testTenantID, feedRuleReq(), "admin-1")

	first, created, err := s.InsertFeedIntake(ctx, feedRow(testTenantID, "evt-1", rule.RuleID, domain.FeedNoRule), "svc")
	if err != nil || !created || first.Outcome != domain.FeedNoRule || first.Attempts != 1 {
		t.Fatalf("first: %+v %v %v", first, created, err)
	}
	again, created, err := s.InsertFeedIntake(ctx, feedRow(testTenantID, "evt-1", rule.RuleID, domain.FeedRuleNotCertified), "svc")
	if err != nil || created || again.IntakeID != first.IntakeID || again.Outcome != domain.FeedNoRule {
		t.Fatalf("a redelivery must change nothing: %+v %v %v", again, created, err)
	}
	// an event no rule matched is its own row, once
	if _, c1, _ := s.InsertFeedIntake(ctx, feedRow(testTenantID, "evt-2", "", domain.FeedNoMapping), "svc"); !c1 {
		t.Fatal("no-mapping row")
	}
	if _, c2, _ := s.InsertFeedIntake(ctx, feedRow(testTenantID, "evt-2", "", domain.FeedNoMapping), "svc"); c2 {
		t.Fatal("no-mapping row must be recorded once per event")
	}

	// a started row must name its obligation and clock, and a gap must not
	bad := feedRow(testTenantID, "evt-3", rule.RuleID, domain.FeedClockStarted)
	if _, _, err := s.InsertFeedIntake(ctx, bad, "svc"); err == nil {
		t.Fatal("a started clock without its obligation and clock ids must be refused")
	}

	upd := feedRow(testTenantID, "evt-1", rule.RuleID, domain.FeedClockStarted)
	upd.ObligationID, upd.ClockID = "11111111-0000-0000-0000-000000000001", "cccccccc-0000-0000-0000-000000000001"
	done, err := s.UpdateFeedIntake(ctx, testTenantID, first.IntakeID, upd, "ops")
	if err != nil || done.Outcome != domain.FeedClockStarted || done.Attempts != 2 || done.ClockID == "" {
		t.Fatalf("re-evaluation: %+v %v", done, err)
	}
	if _, err := s.UpdateFeedIntake(ctx, testTenantID, first.IntakeID, feedRow(testTenantID, "evt-1", rule.RuleID, domain.FeedNoRule), "ops"); err == nil {
		t.Fatal("a started row is final")
	}
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM register_feed_attempts WHERE intake_id = $1`, first.IntakeID).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("every attempt is kept: %d %v", attempts, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE register_feed_attempts SET outcome = 'X'`); err == nil {
		t.Fatal("attempts are append-only")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM register_feed_intake`); err == nil {
		t.Fatal("intake rows are never deleted")
	}

	gaps, err := s.ListFeedIntake(ctx, testTenantID, domain.FeedIntakeFilter{LegalEntityID: feedEntityID, GapsOnly: true})
	if err != nil || len(gaps) != 1 || gaps[0].Outcome != domain.FeedNoMapping {
		t.Fatalf("gaps leave out started clocks: %+v %v", gaps, err)
	}
	counts, _ := s.FeedIntakeCounts(ctx, testTenantID, feedEntityID)
	if counts[domain.FeedClockStarted] != 1 || counts[domain.FeedNoMapping] != 1 {
		t.Fatalf("counts: %+v", counts)
	}
	full, err := s.GetFeedIntake(ctx, testTenantID, first.IntakeID)
	if err != nil || len(full.Event) == 0 {
		t.Fatalf("the stored event is kept for re-evaluation: %+v %v", full, err)
	}
}

func TestRegisterFeed_RowLevelSecurityKeepsTenantsApart(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	ctx := context.Background()
	s := store.New(admin, zap.NewNop())
	rule, _ := s.CreateFeedRule(ctx, testTenantID, feedRuleReq(), "admin-1")
	_, _, _ = s.InsertFeedIntake(ctx, feedRow(testTenantID, "evt-1", rule.RuleID, domain.FeedNoRule), "svc")
	_, _ = s.CreateFeedRule(ctx, otherTenantID, feedRuleReq(), "admin-9")

	app := rlsPool(t, admin)
	count := func(tenant, table string) int {
		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if tenant != "" {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
				t.Fatal(err)
			}
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, table := range []string{"register_feed_rules", "register_feed_intake", "register_feed_attempts"} {
		if n := count("", table); n != 0 {
			t.Fatalf("%s: with no tenant context %d rows were visible", table, n)
		}
	}
	if n := count(testTenantID, "register_feed_rules"); n != 1 {
		t.Fatalf("a tenant sees only its own rules: %d", n)
	}
	if n := count(otherTenantID, "register_feed_intake"); n != 0 {
		t.Fatalf("another tenant sees %d intake rows", n)
	}
	if n := count(testTenantID, "register_feed_intake"); n != 1 {
		t.Fatalf("own intake: %d", n)
	}
}
