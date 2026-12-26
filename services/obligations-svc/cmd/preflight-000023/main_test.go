package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// freshDB creates an empty, throwaway database next to TEST_DATABASE_URL and replays migrations up to (and including) maxMig.
func freshDB(t *testing.T, name string, maxMig string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(cfg.ConnConfig.Database), "test") {
		t.Fatalf("refusing: database %q must contain \"test\"", cfg.ConnConfig.Database)
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	_, _ = admin.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a, err := pgxpool.New(ctx, dsn)
		if err == nil {
			_, _ = a.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
			a.Close()
		}
	})
	c2 := cfg.Copy()
	c2.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, c2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	_, file, _, _ := runtime.Caller(0)
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "..", "..", "deployments", "migrations", "*.up.sql"))
	sort.Strings(files)
	for _, f := range files {
		if maxMig != "" && filepath.Base(f)[:6] > maxMig {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(b)); err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(f), err)
		}
	}
	return pool
}

// relax drops every CHECK that requires a pack: the state of a database that applied the withdrawn 000022 text
// (which this repo no longer carries) and so is exactly what 000023 exists to repair.
func relax(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT conname FROM pg_constraint WHERE conrelid = 'licence_deadline_evaluations'::regclass AND contype = 'c'
		AND pg_get_constraintdef(oid) LIKE '%pack_ref IS NOT NULL%'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	if len(names) == 0 {
		t.Fatal("no strict constraint found to relax")
	}
	for _, n := range names {
		if _, err := pool.Exec(ctx, `ALTER TABLE licence_deadline_evaluations DROP CONSTRAINT "`+n+`"`); err != nil {
			t.Fatal(err)
		}
	}
}

type ev struct {
	id, tenant, entity, permit             string
	seq                                    int
	pred                                   *string
	packRef, packVersion, source, decision *string
}

func sp(s string) *string { return &s }

func insert(t *testing.T, pool *pgxpool.Pool, e ev) {
	t.Helper()
	if e.id == "" {
		e.id = uuid.NewString()
	}
	if e.tenant == "" {
		e.tenant = "aaaaaaaa-0000-0000-0000-000000000001"
	}
	if e.entity == "" {
		e.entity = "bbbbbbbb-0000-0000-0000-000000000001"
	}
	if e.permit == "" {
		e.permit = uuid.NewString()
	}
	if e.seq == 0 {
		e.seq = 1
	}
	_, err := pool.Exec(context.Background(), `INSERT INTO licence_deadline_evaluations (evaluation_id, tenant_id, legal_entity_id, permit_id, permit_version,
		permit_expiry_date, jurisdiction_code, applicability_decision_id, sequence, predecessor_evaluation_id, result, resolution, resolution_hash, rule_id, rule_version,
		rule_hash, pack_ref, pack_version, regime, anchor_date, anchor_source, anchor_precision, direction, magnitude, unit, calendar_code, calendar_version, timezone,
		cutoff_time, effective_date, source_citation, approver, base_date, due_instant, calculation_receipt, receipt_hash, content_hash, as_of, request, idempotency_key,
		request_hash, created_by)
		VALUES ($1,$2,$3,$4,1,'2027-06-30','GB',$5,$6,$7,'CERTIFIED','{"pack_ref":"pack-x"}','rh','r1','1','rhash',$8,$9,'reg','2027-01-01',$10,'DAY','BEFORE',30,'DAYS',
		'GB-ENG',1,'UTC','17:00','2026-01-01','s.1','approver','2027-05-31','2027-05-31T17:00:00Z','{}','rc','ch',now(),'{}',$11,'rq','tester')`,
		e.id, e.tenant, e.entity, e.permit, e.decision, e.seq, e.pred, e.packRef, e.packVersion, e.source, uuid.NewString())
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
}

func run(t *testing.T, pool *pgxpool.Pool) *Report {
	t.Helper()
	rep, err := Run(context.Background(), pool, time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC), options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func TestCleanDatabaseReportsZero(t *testing.T) {
	pool := freshDB(t, "preflight_000023_test_clean", "")
	rep := run(t, pool)
	if rep.Result != ResultZero || rep.OffendingRows != 0 || rep.CertifiedRows != 0 {
		t.Fatalf("empty db: want ZERO, got %s %d (%s)", rep.Result, rep.OffendingRows, rep.ResultReason)
	}
	if rep.Schema.State != SchemaStrictInForce || rep.Schema.WouldRefuse000023 {
		t.Fatalf("post-023 schema: want strict in force and no refusal, got %s refuse=%v", rep.Schema.State, rep.Schema.WouldRefuse000023)
	}
	if rep.WritesPerformed != 0 || !rep.ReadOnly || rep.Schema.TransactionReadOnly != "on" {
		t.Fatalf("not read-only: %+v", rep.Schema)
	}
	out := Summary(rep)
	for _, want := range []string{"PREFLIGHT RESULT", "Tool version", "Schema state", "ZERO", "Report SHA-256"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
}

func TestViolatingRowsAreDetectedOnRelaxedSchema(t *testing.T) {
	// 000022 is a no-op in this repo, so the relaxed state is made by dropping the pack constraints, which is what the
	// withdrawn 000022 text did on databases that applied it.
	pool := freshDB(t, "preflight_000023_test_bad", "000022")
	relax(t, pool)
	dec := sp(uuid.NewString()) // never inserted into applicability_decisions: an orphan reference
	good := ev{packRef: sp("pack-x"), packVersion: sp("1"), source: sp("gazette"), decision: dec}
	insert(t, pool, good)
	noPack := good
	noPack.id, noPack.packRef = uuid.NewString(), nil
	insert(t, pool, noPack)
	blank := good
	blank.id, blank.packVersion = uuid.NewString(), sp("  ")
	insert(t, pool, blank)
	noSource := good
	noSource.id, noSource.source = uuid.NewString(), sp("")
	insert(t, pool, noSource)
	noEntity := good
	noEntity.id, noEntity.entity = uuid.NewString(), "00000000-0000-0000-0000-000000000000"
	insert(t, pool, noEntity)
	noDecision := good
	noDecision.id, noDecision.decision = uuid.NewString(), nil
	insert(t, pool, noDecision)
	mismatch := good
	mismatch.id, mismatch.packRef = uuid.NewString(), sp("pack-other")
	insert(t, pool, mismatch)
	// a successor whose predecessor is a row of a different permit: a broken chain
	broken := good
	broken.id, broken.seq, broken.pred = uuid.NewString(), 2, sp(good.id)
	if good.id == "" {
		// good.id was assigned inside insert on a copy; re-read it
	}
	var firstID string
	if err := pool.QueryRow(context.Background(), `SELECT evaluation_id::text FROM licence_deadline_evaluations WHERE pack_ref = 'pack-x' AND source_citation = 's.1' ORDER BY created_at LIMIT 1`).Scan(&firstID); err != nil {
		t.Fatal(err)
	}
	broken.pred = sp(firstID) // a different permit_id from broken.permit
	insert(t, pool, broken)

	// an uncertified row never counts
	if _, err := pool.Exec(context.Background(), `INSERT INTO licence_deadline_evaluations (tenant_id, legal_entity_id, permit_id, sequence, result, reasons, action_required, content_hash, as_of, request, idempotency_key, request_hash, created_by)
		VALUES (gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, 'NOT_CHECKED', '["x"]', '{"a":1}', 'c', now(), '{}', 'k-nc', 'h', 't')`); err != nil {
		t.Fatal(err)
	}

	rep := run(t, pool)
	if rep.Result != ResultNonZero {
		t.Fatalf("want NONZERO, got %s (%s)", rep.Result, rep.ResultReason)
	}
	if rep.Schema.State != SchemaPackRelaxed || !rep.Schema.WouldRefuse000023 {
		t.Fatalf("want relaxed schema and 000023 refusing, got %s refuse=%v", rep.Schema.State, rep.Schema.WouldRefuse000023)
	}
	if rep.CertifiedRows != 8 {
		t.Fatalf("certified rows = %d, want 8", rep.CertifiedRows)
	}
	want := map[string]int{
		CodePackRefMissing: 1, CodePackVersionMissing: 1, CodePackResolutionMismatch: 1, CodeEntityScopeMissing: 1, CodeSourceMissing: 1,
		CodeApplicabilityMissing: 1, CodeApplicabilityOrphan: 7, CodePredecessorBroken: 1,
	}
	for code, n := range want {
		if rep.CountsByCode[code] != n {
			t.Errorf("count %s = %d, want %d (all: %v)", code, rep.CountsByCode[code], n, rep.CountsByCode)
		}
	}
	// the one fully valid row except for its orphan decision is flagged only for that
	ids := map[string][]string{}
	for _, r := range rep.Rows {
		ids[r.EvaluationID] = r.Codes
		if r.TenantID == "" || r.PermitID == "" {
			t.Errorf("row identifiers missing: %+v", r)
		}
	}
	if len(ids[noPack.id]) == 0 || ids[noPack.id][0] != CodePackRefMissing {
		t.Errorf("row without pack not identified first by PACK_REF_MISSING: %v", ids[noPack.id])
	}
	if rep.OffendingRows != 8 {
		t.Errorf("offending rows = %d, want 8", rep.OffendingRows)
	}
	// nothing was changed
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM licence_deadline_evaluations`).Scan(&n)
	if n != 9 {
		t.Fatalf("row count changed: %d", n)
	}
	// determinism: same data, same digest
	if again := run(t, pool); again.ContentSHA256 != rep.ContentSHA256 {
		t.Fatal("report digest is not stable")
	}
	// and the migration really would refuse, so the tool's prediction is right
	b, _ := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000023_licence_deadline_pack_required.up.sql"))
	if _, err := pool.Exec(context.Background(), string(b)); err == nil || !strings.Contains(err.Error(), "000023 refused") {
		t.Fatalf("000023 should refuse on this data, got %v", err)
	}
	if s := Summary(rep); !strings.Contains(s, "NON-ZERO") || !strings.Contains(s, noPackLabel()) {
		t.Fatalf("summary:\n%s", s)
	}
}

func noPackLabel() string { return fmt.Sprintf("%-34s %d", CodePackRefMissing, 1) }

func TestRelaxedSchemaWithNoViolationIsZeroAndWouldNotRefuse(t *testing.T) {
	pool := freshDB(t, "preflight_000023_test_relaxed_clean", "000022")
	relax(t, pool)
	rep := run(t, pool)
	if rep.Result != ResultZero || rep.Schema.State != SchemaPackRelaxed || rep.Schema.WouldRefuse000023 {
		t.Fatalf("got %s %s refuse=%v", rep.Result, rep.Schema.State, rep.Schema.WouldRefuse000023)
	}
}

func TestPre021SchemaIsIncompleteNotZero(t *testing.T) {
	pool := freshDB(t, "preflight_000023_test_pre021", "000020")
	rep := run(t, pool)
	if rep.Result != ResultIncomplete || rep.Schema.State != SchemaTableAbsent {
		t.Fatalf("got %s %s", rep.Result, rep.Schema.State)
	}
}

func TestRoleSubjectToRLSIsIncompleteNotZero(t *testing.T) {
	pool := freshDB(t, "preflight_000023_test_rls", "")
	ctx := context.Background()
	for _, s := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='preflight_rls_test') THEN CREATE ROLE preflight_rls_test LOGIN PASSWORD 'x' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO preflight_rls_test`, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO preflight_rls_test`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "preflight_rls_test", "x"
	rp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()
	rep := run(t, rp)
	if rep.Result != ResultIncomplete {
		t.Fatalf("RLS-limited role must not yield ZERO, got %s", rep.Result)
	}
}

func TestExitCodes(t *testing.T) {
	if exitCode(&Report{Result: ResultZero}) != 0 || exitCode(&Report{Result: ResultNonZero}) != 3 || exitCode(&Report{Result: ResultIncomplete}) != 4 {
		t.Fatal("exit codes")
	}
}

func TestTransactionIsReadOnly(t *testing.T) {
	pool := freshDB(t, "preflight_000023_test_ro", "")
	ctx := context.Background()
	for _, stmt := range []string{
		`INSERT INTO event_outbox (tenant_id, event_type, event_payload, destination) VALUES (gen_random_uuid(), 'x', '{}', 'KAFKA')`,
		`CREATE TABLE preflight_should_not_exist (a int)`,
	} {
		tx, err := openReadOnly(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		var ro string
		if err := tx.QueryRow(ctx, `SHOW transaction_read_only`).Scan(&ro); err != nil || ro != "on" {
			t.Fatalf("transaction_read_only = %q, %v", ro, err)
		}
		if _, err := tx.Exec(ctx, stmt); err == nil || !strings.Contains(err.Error(), "read-only transaction") {
			t.Fatalf("write must be refused as read-only, got %v for %s", err, stmt)
		}
		_ = tx.Rollback(ctx)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox rows = %d, %v", n, err)
	}
}
