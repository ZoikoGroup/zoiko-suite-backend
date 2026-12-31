package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/store"
)

const dlPermitID = "bbbbbbbb-0000-0000-0000-0000000000b1"

func dlInputs(expiry string, ruleVersion string) domain.DeadlineInputs {
	m := 90
	return domain.DeadlineInputs{
		Now:    time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC),
		Permit: &domain.PermitFacts{PermitID: dlPermitID, PermitVersion: 4, LegalEntityID: feedEntityID, Jurisdiction: "GB", Status: "ACTIVE", ExpiryDate: expiry},
		Decision: &domain.ApplicabilityFacts{ApplicabilityDecisionID: "dddddddd-0000-0000-0000-0000000000d1", Decision: "APPLICABLE", JurisdictionCode: "GB",
			EntityRef: feedEntityID, SourceRuleRef: "GB_LICENCE_RENEWAL", EffectiveFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
		Resolution: &domain.RuleResolution{Status: domain.ResolutionResolved, Jurisdiction: "GB", Regime: "GB-TRADE", RuleID: "rule-9", RuleVersion: ruleVersion,
			RuleHash: "sha256:r9v" + ruleVersion, PackRef: "gb-trade", PackVersion: "1.4.0", AnchorKind: domain.AnchorPermitExpiry, AnchorPrecision: domain.PrecisionDate,
			Direction: domain.DirectionBefore, Magnitude: &m, Unit: domain.UnitDays, Convention: domain.ConventionPrevious, CalendarCode: "gb-eng", CalendarVersion: 3,
			Timezone: "Europe/London", CutoffTime: "17:00", EffectiveDate: "2025-01-01", SourceCitation: "s.14", Approver: "counsel-7", Inclusion: "EXCLUSIVE", MonthEnd: "CLAMP_TO_LAST_DAY", CalendarDigest: "sha256:cal3"},
		Calendar: &domain.CalendarVersion{CalendarCode: "gb-eng", Version: 3, Status: "PUBLISHED", Timezone: "Europe/London", WeekendDays: []int{0, 6}, Holidays: []string{"2026-12-31"}, ContentDigest: "sha256:cal3"},
	}
}

func dlParams(in domain.DeadlineInputs, key string, expected int) domain.RecordDeadlineParams {
	return domain.RecordDeadlineParams{LegalEntityID: feedEntityID, PermitID: dlPermitID, DecisionID: "dddddddd-0000-0000-0000-0000000000d1", ExpectedVersion: expected,
		Inputs: in, Outcome: domain.EvaluateLicenceDeadline(in), Request: json.RawMessage(`{"permit_id":"` + dlPermitID + `"}`), IdempotencyKey: key,
		RequestHash: "h-" + key, CorrelationID: "corr-1", Actor: "user-1"}
}

func TestLicenceDeadline_ChainSuccessorsHistoryAndVersioning(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()

	first, created, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-03-31", "2"), "k1", 0))
	if err != nil || !created || first.Sequence != 1 || !first.Certified {
		t.Fatalf("first: %v %v %+v", err, created, first)
	}
	if first.DueInstant == nil || first.DueInstant.UTC().Format(time.RFC3339) != "2026-12-30T17:00:00Z" || first.RuleHash == nil || *first.RuleHash != "sha256:r9v2" ||
		first.CalculationReceipt == nil || first.CalculationReceipt.RuleHash != "sha256:r9v2" || first.ResolutionHash == nil || first.ReceiptHash == nil || len(first.Adjustments) != 1 ||
		first.Resolution == nil || first.Resolution.Approver != "counsel-7" || first.PermitExpiryDate == nil || *first.PermitExpiryDate != "2027-03-31" {
		t.Fatalf("calculation not persisted: %+v", first)
	}

	// stale expected_version -> conflict, nothing appended
	if _, _, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-06-30", "2"), "k-stale", 0)); !errors.Is(err, domain.ErrDeadlineVersionConflict) {
		t.Fatalf("stale version must conflict: %v", err)
	}
	if _, _, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-06-30", "2"), "k-future", 5)); !errors.Is(err, domain.ErrDeadlineVersionConflict) {
		t.Fatalf("future version must conflict: %v", err)
	}

	// replay determinism: the same inputs add no row
	same, created, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-03-31", "2"), "k-same", 1))
	if err != nil || created || !same.Unchanged || same.EvaluationID != first.EvaluationID {
		t.Fatalf("unchanged re-evaluation: %v %v %+v", err, created, same)
	}

	// expiry correction -> successor
	second, created, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-06-30", "2"), "k2", 1))
	if err != nil || !created || second.Sequence != 2 || second.PredecessorID == nil || *second.PredecessorID != first.EvaluationID {
		t.Fatalf("second: %v %+v", err, second)
	}
	// rule version change -> successor
	third, _, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-06-30", "3"), "k3", 2))
	if err != nil || third.Sequence != 3 || *third.PredecessorID != second.EvaluationID {
		t.Fatalf("third: %v %+v", err, third)
	}
	has := func(s []string, v string) bool {
		for _, x := range s {
			if x == v {
				return true
			}
		}
		return false
	}
	if !has(second.ChangeReasons, domain.ChangePermitExpiry) || !has(third.ChangeReasons, domain.ChangeRuleVersion) || has(third.ChangeReasons, domain.ChangePermitExpiry) {
		t.Fatalf("change reasons: %v / %v", second.ChangeReasons, third.ChangeReasons)
	}
	// history intact
	old, err := s.GetDeadlineEvaluation(ctx, testTenantID, first.EvaluationID)
	if err != nil || !old.DueInstant.Equal(*first.DueInstant) || *old.RuleHash != "sha256:r9v2" {
		t.Fatalf("history changed: %v %+v", err, old)
	}
	head, err := s.LatestDeadlineEvaluation(ctx, testTenantID, dlPermitID)
	if err != nil || head.EvaluationID != third.EvaluationID {
		t.Fatalf("head: %v", err)
	}
	if list, err := s.ListDeadlineEvaluations(ctx, testTenantID, feedEntityID, dlPermitID, 10); err != nil || len(list) != 3 || list[0].Sequence != 3 {
		t.Fatalf("list: %v %d", err, len(list))
	}

	// replay by key and key conflict
	if got, err := s.FindDeadlineEvaluationByKey(ctx, testTenantID, "k2", "h-k2"); err != nil || got == nil || got.EvaluationID != second.EvaluationID {
		t.Fatalf("find: %v %+v", err, got)
	}
	if _, err := s.FindDeadlineEvaluationByKey(ctx, testTenantID, "k2", "other"); !errors.Is(err, store.ErrLicenceKeyConflict) {
		t.Fatalf("key conflict: %v", err)
	}

	// a status correction that leaves the permit provisional supersedes with an uncertified row: no clock, an action, 2 events
	pending := dlInputs("2027-06-30", "3")
	pending.Permit.Status = "PENDING"
	fourth, _, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(pending, "k4", 3))
	if err != nil || fourth.Result != domain.DeadlineNotChecked || fourth.DueInstant != nil || fourth.BaseDate != nil || fourth.CalculationReceipt != nil || fourth.RuleHash != nil ||
		fourth.ActionRequired == nil || len(fourth.Reasons) == 0 {
		t.Fatalf("uncertified successor: %v %+v", err, fourth)
	}
	var evaluated, actions int
	_ = pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE event_type='obligation.licence_deadline.evaluated'),
		count(*) FILTER (WHERE event_type='obligation.licence_deadline.action_required') FROM event_outbox`).Scan(&evaluated, &actions)
	if evaluated != 4 || actions != 1 {
		t.Fatalf("events: evaluated=%d action_required=%d", evaluated, actions)
	}

	// tenant isolation
	if _, err := s.GetDeadlineEvaluation(ctx, otherTenantID, first.EvaluationID); !errors.Is(err, domain.ErrDeadlineEvaluationNotFound) {
		t.Fatalf("another tenant must not see it: %v", err)
	}
	if h, _ := s.LatestDeadlineEvaluation(ctx, otherTenantID, dlPermitID); h != nil {
		t.Fatal("another tenant must not see the chain")
	}
}

func TestLicenceDeadline_DatabaseRefusesUncertifiedClocksAndRewrites(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()
	e, _, err := s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-03-31", "2"), "k1", 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE licence_deadline_evaluations SET result = 'NOT_CHECKED' WHERE evaluation_id = $1`, e.EvaluationID); err == nil {
		t.Fatal("the table is append-only")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM licence_deadline_evaluations WHERE evaluation_id = $1`, e.EvaluationID); err == nil {
		t.Fatal("the table is append-only")
	}
	ins := func(result, extra, cols string) error {
		_, err := pool.Exec(ctx, `INSERT INTO licence_deadline_evaluations (tenant_id, legal_entity_id, permit_id, sequence, result, reasons, content_hash, as_of, request,
			idempotency_key, request_hash, created_by `+cols+`) VALUES ($1,$2,$3,1,$4,'[{"code":"x"}]','h',now(),'{}','kx','hx','u' `+extra+`)`, testTenantID, feedEntityID,
			"cccccccc-0000-0000-0000-0000000000c1", result)
		return err
	}
	if err := ins("NOT_CHECKED", `, now()`, `, due_instant`); err == nil {
		t.Fatal("an uncertified row must not carry a due instant")
	}
	if err := ins("CERTIFIED", `, now()`, `, due_instant`); err == nil {
		t.Fatal("a certified row must carry the whole resolution")
	}
	if err := ins("NOT_CHECKED", ``, ``); err == nil {
		t.Fatal("an uncertified row must carry an assigned action")
	}
	if err := ins("NOT_CHECKED", `, '{"action_type":"X"}'`, `, action_required`); err != nil {
		t.Fatalf("a well-formed uncertified row is accepted: %v", err)
	}
}

func TestLicenceDeadline_ConcurrentWritersOneWinsTheVersion(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// each writer saw "no evaluation yet" and holds a different conclusion
			_, _, errs[i] = s.RecordDeadlineEvaluation(ctx, testTenantID, dlParams(dlInputs("2027-03-"+[]string{"10", "11", "12", "13"}[i], "2"), "kc"+string(rune('a'+i)), 0))
		}(i)
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrDeadlineVersionConflict):
			conflict++
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 || conflict != 3 {
		t.Fatalf("exactly one writer may win version 1: ok=%d conflict=%d", ok, conflict)
	}
}

func TestLicenceEvaluation_LegacyRowsReadAsUnverified(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	s := store.New(pool, zap.NewNop())
	e, _, err := s.RecordLicenceEvaluation(context.Background(), testTenantID, licenceParams("legacy-1", "h"))
	if err != nil || e.CertificationStatus != domain.CertificationLegacy || e.Certified {
		t.Fatalf("a 000020 evaluation is legacy/unverified, never certified: %v %+v", err, e)
	}
}

// CTO round 2, Q2: a certified row carries the released pack and its version. The database refuses one without, whatever else it
// holds, and migration 000023 restores that rule on a database that applied the withdrawn 000022 text, without inventing a pack.
const certifiedNoPackInsert = `INSERT INTO licence_deadline_evaluations (evaluation_id, tenant_id, legal_entity_id, permit_id, sequence, result, due_instant,
	permit_version, permit_expiry_date, jurisdiction_code, applicability_decision_id, rule_id, rule_version, rule_hash, regime, anchor_date, anchor_source,
	anchor_precision, direction, magnitude, unit, calendar_code, calendar_version, timezone, cutoff_time, effective_date, source_citation, approver,
	base_date, calculation_receipt, receipt_hash, resolution_hash, content_hash, as_of, request, idempotency_key, request_hash, created_by)
	VALUES (gen_random_uuid(), $1, $2, gen_random_uuid(), 1, 'CERTIFIED', now(), 1, '2027-03-31', 'GB', gen_random_uuid(), 'r', '1', 'h', 'GB-TRADE',
	'2027-03-31', 'PERMIT_EXPIRY', 'DATE', 'BEFORE', 30, 'DAYS', 'gb-eng', 3, 'Europe/London', '17:00', '2025-01-01', 's.14', 'counsel',
	'2027-03-01', '{}', 'h', 'h', 'h', now(), '{}', $3, 'h', 'x')`

func TestLicenceDeadline_ACertifiedRowWithoutAPackIsRefusedAndMigration23RestoresTheRule(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)
	ctx := context.Background()

	// 1. A fresh database refuses it.
	if _, err := pool.Exec(ctx, certifiedNoPackInsert, testTenantID, feedEntityID, "k-fresh"); err == nil {
		t.Fatal("a certified row without a pack was accepted on a fresh database")
	}

	// 2. Rehearse a database that applied the withdrawn text: the pack requirement is gone and such a row is accepted.
	relax := `DO $$ DECLARE c TEXT; BEGIN
		FOR c IN SELECT conname FROM pg_constraint WHERE conrelid = 'licence_deadline_evaluations'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%pack_ref IS NOT NULL%'
		LOOP EXECUTE format('ALTER TABLE licence_deadline_evaluations DROP CONSTRAINT %I', c); END LOOP; END $$;
		ALTER TABLE licence_deadline_evaluations ADD CONSTRAINT ck_licence_deadline_certified_complete CHECK (result <> 'CERTIFIED' OR (rule_id IS NOT NULL AND resolution_hash IS NOT NULL))`
	if _, err := pool.Exec(ctx, relax); err != nil {
		t.Fatalf("rehearsal setup: %v", err)
	}
	if _, err := pool.Exec(ctx, certifiedNoPackInsert, testTenantID, feedEntityID, "k-relaxed"); err != nil {
		t.Fatalf("the rehearsal database should have accepted it: %v", err)
	}

	up, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000023_licence_deadline_pack_required.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// 3. With such a row present the migration stops and says why: it never invents a pack or rewrites the row.
	if _, err := pool.Exec(ctx, string(up)); err == nil || !strings.Contains(err.Error(), "000023 refused") {
		t.Fatalf("the migration must refuse while a certified row without a pack exists: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM licence_deadline_evaluations WHERE result = 'CERTIFIED' AND pack_ref IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the offending row must be left exactly as it was: %d %v", n, err)
	}

	// 4. Once the offending row has been dealt with by a reviewed procedure (here: removed with the append-only trigger off, as a
	// superuser would), the migration restores the rule, and running it again changes nothing.
	for _, q := range []string{`ALTER TABLE licence_deadline_evaluations DISABLE TRIGGER licence_deadline_evaluations_append_only`,
		`DELETE FROM licence_deadline_evaluations`, `ALTER TABLE licence_deadline_evaluations ENABLE TRIGGER licence_deadline_evaluations_append_only`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, string(up)); err != nil {
			t.Fatalf("migration run %d: %v", i+1, err)
		}
	}
	if _, err := pool.Exec(ctx, certifiedNoPackInsert, testTenantID, feedEntityID, "k-restored"); err == nil || !strings.Contains(err.Error(), "ck_licence_deadline_certified_complete") {
		t.Fatalf("after 000023 a certified row without a pack must be refused by the certified-complete constraint: %v", err)
	}
}
