//go:build integration

package store_test

// BR-04a, database layer (migration 000025): the constraints and triggers that
// hold even if the service is bypassed. Raw SQL on purpose: each case is one
// rule the database itself must refuse.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	exactRulesJSON = `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]}],"ambiguity":"LEAVE_UNMATCHED"}`
	tolRulesJSON   = `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},` +
		`{"id":"DATE1","kind":"DATE_TOLERANCE","action":"PROPOSE",` +
		`"tolerance":{"source":"financial-control-svc","metric":"BANK_RECON_DATE","context":"BANK_RECONCILIATION_MATCHING"}}],"ambiguity":"LEAVE_UNMATCHED"}`
	digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type ruleDB struct {
	t              *testing.T
	tenant, entity string
	ctx            context.Context
}

func newRuleDB(t *testing.T) *ruleDB {
	return &ruleDB{t: t, tenant: uuid.NewString(), entity: uuid.NewString(), ctx: context.Background()}
}

func (d *ruleDB) exec(sql string, args ...any) error {
	_, err := testPool.Exec(d.ctx, sql, args...)
	return err
}

func (d *ruleDB) ruleSet(name string) string {
	id := uuid.NewString()
	require.NoError(d.t, d.exec(`INSERT INTO matching_rule_sets (rule_set_id, tenant_id, legal_entity_id, name, created_by)
		VALUES ($1, $2, $3, $4, 'author-1')`, id, d.tenant, d.entity, name))
	return id
}

// version inserts a draft version and returns its id.
func (d *ruleDB) version(setID string, n int, rules, digest, effective string) (string, error) {
	id := uuid.NewString()
	err := d.exec(`INSERT INTO matching_rule_versions (rule_version_id, tenant_id, legal_entity_id, rule_set_id, version, rules,
		rules_sha256, effective_from, reason, created_by) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8::date, 'why', 'author-1')`,
		id, d.tenant, d.entity, setID, n, rules, digest, effective)
	return id, err
}

func (d *ruleDB) approve(versionID, by string) error {
	return d.exec(`UPDATE matching_rule_versions SET approved_by = $2, approved_at = now() WHERE rule_version_id = $1`, versionID, by)
}

func (d *ruleDB) approvedVersion(setID string, n int, rules, digest string) string {
	id, err := d.version(setID, n, rules, digest, "2026-01-01")
	require.NoError(d.t, err)
	require.NoError(d.t, d.approve(id, "approver-1"))
	return id
}

func (d *ruleDB) run(status string) string {
	return seedRun(d.t, d.tenant, d.entity, uuid.NewString(), "2026-11-30", status, nil, nil)
}

func (d *ruleDB) pin(runID, setID, versionID string, n int, digest string, tol bool) error {
	if !tol {
		return d.exec(`INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id,
			rule_version, rules_sha256, resolution_date, pinned_by) VALUES ($1, $2, $3, $4, $5, $6, $7, '2026-12-03', 'binder-1')`,
			runID, d.tenant, d.entity, setID, versionID, n, digest)
	}
	return d.exec(`INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id,
		rule_version, rules_sha256, resolution_date, pinned_by,
		tol_policy_id, tol_policy_version, tol_metric, tol_context, tol_absolute, tol_percentage, tol_percentage_base, tol_date_days,
		tol_date_basis, tol_currency, tol_permitted_contexts, tol_effective_from, tol_approved_by, tol_approved_at,
		tol_resolved_as_of, tol_digest)
		VALUES ($1, $2, $3, $4, $5, $6, $7, '2026-12-03', 'binder-1',
		        $8, 2, 'BANK_RECON_DATE', 'BANK_RECONCILIATION_MATCHING', '0', '0', 'TRANSACTION_AMOUNT', 3,
		        'CALENDAR', 'USD', ARRAY['BANK_RECONCILIATION_MATCHING'], '2026-11-01', 'tol-approver', now(),
		        '2026-12-03', $9)`,
		runID, d.tenant, d.entity, setID, versionID, n, digest, uuid.NewString(), digestB)
}

func requireDBRefuses(t *testing.T, err error, fragment string) {
	t.Helper()
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), strings.ToLower(fragment))
}

func TestRuleDB_RuleSetNameUniquePerEntity(t *testing.T) {
	d := newRuleDB(t)
	d.ruleSet("main")
	requireDBRefuses(t, d.exec(`INSERT INTO matching_rule_sets (tenant_id, legal_entity_id, name, created_by) VALUES ($1, $2, 'main', 'x')`,
		d.tenant, d.entity), "uq_matching_rule_sets_name")
	// Another entity may use the same name.
	require.NoError(t, d.exec(`INSERT INTO matching_rule_sets (tenant_id, legal_entity_id, name, created_by) VALUES ($1, $2, 'main', 'x')`,
		d.tenant, uuid.NewString()))
}

func TestRuleDB_RuleSetIsAppendOnly(t *testing.T) {
	d := newRuleDB(t)
	id := d.ruleSet("main")
	requireDBRefuses(t, d.exec(`UPDATE matching_rule_sets SET name = 'other' WHERE rule_set_id = $1`, id), "append-only")
	requireDBRefuses(t, d.exec(`DELETE FROM matching_rule_sets WHERE rule_set_id = $1`, id), "append-only")
}

func TestRuleDB_VersionMustReferenceASetOfTheSameScope(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	// Same set, wrong entity: refused by the composite foreign key.
	err := d.exec(`INSERT INTO matching_rule_versions (tenant_id, legal_entity_id, rule_set_id, version, rules, rules_sha256, effective_from, reason, created_by)
		VALUES ($1, $2, $3, 1, $4::jsonb, $5, '2026-01-01', 'why', 'a')`, d.tenant, uuid.NewString(), set, exactRulesJSON, digestA)
	requireDBRefuses(t, err, "fk_matching_rule_versions_set")
	// Same set, wrong tenant.
	err = d.exec(`INSERT INTO matching_rule_versions (tenant_id, legal_entity_id, rule_set_id, version, rules, rules_sha256, effective_from, reason, created_by)
		VALUES ($1, $2, $3, 1, $4::jsonb, $5, '2026-01-01', 'why', 'a')`, uuid.NewString(), d.entity, set, exactRulesJSON, digestA)
	requireDBRefuses(t, err, "fk_matching_rule_versions_set")
}

func TestRuleDB_VersionShape(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	_, err := d.version(set, 1, exactRulesJSON, digestA, "2026-01-01")
	require.NoError(t, err)
	_, err = d.version(set, 1, exactRulesJSON, digestA, "2026-01-01")
	requireDBRefuses(t, err, "uq_matching_rule_versions_number") // version numbers are unique per set
	_, err = d.version(set, 0, exactRulesJSON, digestA, "2026-01-01")
	requireDBRefuses(t, err, "matching_rule_versions_version")
	_, err = d.version(set, 2, exactRulesJSON, "not-a-digest", "2026-01-01")
	requireDBRefuses(t, err, "matching_rule_versions_digest")
	_, err = d.version(set, 3, `[]`, digestA, "2026-01-01")
	requireDBRefuses(t, err, "matching_rule_versions_rules_object")
	_, err = d.version(set, 4, `{"passes":{}}`, digestA, "2026-01-01")
	requireDBRefuses(t, err, "matching_rule_versions_rules_object")
	requireDBRefuses(t, d.exec(`INSERT INTO matching_rule_versions (tenant_id, legal_entity_id, rule_set_id, version, rules, rules_sha256, effective_from, reason, created_by)
		VALUES ($1, $2, $3, 5, $4::jsonb, $5, '2026-01-01', '  ', 'a')`, d.tenant, d.entity, set, exactRulesJSON, digestA), "matching_rule_versions_reason")
}

func TestRuleDB_ApprovalLifecycle(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v, err := d.version(set, 1, exactRulesJSON, digestA, "2026-01-01")
	require.NoError(t, err)

	// Born a draft: cannot be inserted already approved.
	requireDBRefuses(t, d.exec(`INSERT INTO matching_rule_versions (tenant_id, legal_entity_id, rule_set_id, version, rules, rules_sha256, effective_from, reason, created_by, approved_by, approved_at)
		VALUES ($1, $2, $3, 2, $4::jsonb, $5, '2026-01-01', 'why', 'a', 'b', now())`, d.tenant, d.entity, set, exactRulesJSON, digestA), "created as a draft")

	// A draft's rules cannot be edited, only approved.
	requireDBRefuses(t, d.exec(`UPDATE matching_rule_versions SET rules = $2::jsonb WHERE rule_version_id = $1`, v, tolRulesJSON), "can only be approved")
	// Maker-checker: the creator cannot approve.
	requireDBRefuses(t, d.approve(v, "author-1"), "matching_rule_versions_maker_checker")
	// Approval changes nothing else.
	requireDBRefuses(t, d.exec(`UPDATE matching_rule_versions SET approved_by = 'approver-1', approved_at = now(), rules = $2::jsonb WHERE rule_version_id = $1`, v, tolRulesJSON), "cannot change")
	requireDBRefuses(t, d.exec(`UPDATE matching_rule_versions SET approved_by = 'approver-1', approved_at = now(), effective_from = '2025-01-01' WHERE rule_version_id = $1`, v), "cannot change")
	// A pair: approver without a time is refused.
	requireDBRefuses(t, d.exec(`UPDATE matching_rule_versions SET approved_by = 'approver-1' WHERE rule_version_id = $1`, v), "matching_rule_versions_approval")

	require.NoError(t, d.approve(v, "approver-1"))

	// Approved: immutable in every column, never deleted, never re-approved.
	for name, sql := range map[string]string{
		"rules":      `UPDATE matching_rule_versions SET rules = '{"schema":1,"passes":[]}'::jsonb WHERE rule_version_id = $1`,
		"digest":     `UPDATE matching_rule_versions SET rules_sha256 = '` + digestB + `' WHERE rule_version_id = $1`,
		"effective":  `UPDATE matching_rule_versions SET effective_from = '2020-01-01' WHERE rule_version_id = $1`,
		"approver":   `UPDATE matching_rule_versions SET approved_by = 'someone-else' WHERE rule_version_id = $1`,
		"un-approve": `UPDATE matching_rule_versions SET approved_by = NULL, approved_at = NULL WHERE rule_version_id = $1`,
		"reason":     `UPDATE matching_rule_versions SET reason = 'changed' WHERE rule_version_id = $1`,
		"delete":     `DELETE FROM matching_rule_versions WHERE rule_version_id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			err := d.exec(sql, v)
			require.Error(t, err)
			require.True(t, strings.Contains(err.Error(), "immutable") || strings.Contains(err.Error(), "never deleted"), err.Error())
		})
	}
}

func TestRuleDB_NoBackdatedApproval(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v1, _ := d.version(set, 1, exactRulesJSON, digestA, "2026-06-01")
	require.NoError(t, d.approve(v1, "approver-1"))
	v2, _ := d.version(set, 2, exactRulesJSON, digestB, "2026-03-01") // dated before the approved v1
	requireDBRefuses(t, d.approve(v2, "approver-1"), "matching_rule_backdated")
	v3, _ := d.version(set, 3, exactRulesJSON, digestB, "2026-06-01") // same date is fine; the later version governs
	require.NoError(t, d.approve(v3, "approver-1"))
}

func TestRuleDB_PinOnlyApprovedAndEffectiveVersion(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	draft, _ := d.version(set, 1, exactRulesJSON, digestA, "2026-01-01")
	requireDBRefuses(t, d.pin(d.run("DRAFT"), set, draft, 1, digestA, false), "unapproved")

	future, _ := d.version(set, 2, exactRulesJSON, digestB, "2027-01-01")
	require.NoError(t, d.approve(future, "approver-1"))
	requireDBRefuses(t, d.pin(d.run("DRAFT"), set, future, 2, digestB, false), "before its effective date")
}

func TestRuleDB_PinHappyPathAndSingleness(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	run := d.run("DRAFT")
	require.NoError(t, d.pin(run, set, v, 1, digestA, false))
	// One pin per run — the replacement of a pin is a second row for the same run.
	v2 := d.approvedVersion(set, 2, exactRulesJSON, digestB)
	requireDBRefuses(t, d.pin(run, set, v2, 2, digestB, false), "reconciliation_run_matching_pins_pkey")
}

func TestRuleDB_PinIsBoundToTheRulesDigestAndVersion(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	requireDBRefuses(t, d.pin(d.run("DRAFT"), set, v, 1, digestB, false), "fk_pin_rule_version") // digest differs from the version's
	requireDBRefuses(t, d.pin(d.run("DRAFT"), set, v, 2, digestA, false), "fk_pin_rule_version") // version number differs
}

func TestRuleDB_PinScopeConsistency(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	// A run of ANOTHER entity cannot hold this entity's rules.
	other := seedRun(t, d.tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", "DRAFT", nil, nil)
	requireDBRefuses(t, d.pin(other, set, v, 1, digestA, false), "fk_pin_run")
	// A run of another tenant likewise.
	foreign := seedRun(t, uuid.NewString(), d.entity, uuid.NewString(), "2026-11-30", "DRAFT", nil, nil)
	requireDBRefuses(t, d.pin(foreign, set, v, 1, digestA, false), "fk_pin_run")
	// A pin claiming a tenant that is not the run's.
	run := d.run("DRAFT")
	err := d.exec(`INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id, rule_version, rules_sha256, resolution_date, pinned_by)
		VALUES ($1, $2, $3, $4, $5, 1, $6, '2026-12-03', 'b')`, run, uuid.NewString(), d.entity, set, v, digestA)
	requireDBRefuses(t, err, "fk_pin")
}

func TestRuleDB_PinOnlyOnADraftRun(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	for _, status := range []string{"RUNNING", "EXCEPTIONS_OPEN", "READY_FOR_CERTIFICATION", "CERTIFIED", "SUPERSEDED", "FAILED", "REPERFORMED"} {
		t.Run(status, func(t *testing.T) {
			requireDBRefuses(t, d.pin(d.run(status), set, v, 1, digestA, false), "only be pinned to a draft run")
		})
	}
	// A superseded run is refused whatever its status says.
	newer := d.run("DRAFT")
	old := seedRun(t, d.tenant, d.entity, uuid.NewString(), "2026-11-30", "DRAFT", nil, &newer)
	requireDBRefuses(t, d.pin(old, set, v, 1, digestA, false), "only be pinned to a draft run")
}

func TestRuleDB_PinIsAppendOnly(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	run := d.run("DRAFT")
	require.NoError(t, d.pin(run, set, v, 1, digestA, false))
	requireDBRefuses(t, d.exec(`UPDATE reconciliation_run_matching_pins SET pinned_by = 'x' WHERE run_id = $1`, run), "append-only")
	requireDBRefuses(t, d.exec(`DELETE FROM reconciliation_run_matching_pins WHERE run_id = $1`, run), "append-only")
}

func TestRuleDB_PinToleranceAgreesWithTheRules(t *testing.T) {
	d := newRuleDB(t)
	exactSet, tolSet := d.ruleSet("exact"), d.ruleSet("tolerant")
	exactV := d.approvedVersion(exactSet, 1, exactRulesJSON, digestA)
	tolV := d.approvedVersion(tolSet, 1, tolRulesJSON, digestA)

	// Exact-only rules pin without any tolerance, and refuse one.
	require.NoError(t, d.pin(d.run("DRAFT"), exactSet, exactV, 1, digestA, false))
	requireDBRefuses(t, d.pin(d.run("DRAFT"), exactSet, exactV, 1, digestA, true), "does not agree")
	// Rules that reference a tolerance cannot be pinned without it.
	requireDBRefuses(t, d.pin(d.run("DRAFT"), tolSet, tolV, 1, digestA, false), "does not agree")
	require.NoError(t, d.pin(d.run("DRAFT"), tolSet, tolV, 1, digestA, true))
}

func TestRuleDB_PinToleranceMustBeComplete(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("tolerant")
	v := d.approvedVersion(set, 1, tolRulesJSON, digestA)
	run := d.run("DRAFT")
	// Only some provenance columns: refused (all or nothing).
	err := d.exec(`INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id, rule_version, rules_sha256,
		resolution_date, pinned_by, tol_policy_id, tol_metric, tol_context) VALUES ($1, $2, $3, $4, $5, 1, $6, '2026-12-03', 'b', $7, 'BANK_RECON_DATE', 'BANK_RECONCILIATION_MATCHING')`,
		run, d.tenant, d.entity, set, v, digestA, uuid.NewString())
	requireDBRefuses(t, err, "pin_tolerance_all_or_nothing")
}

func TestRuleDB_PinToleranceSanity(t *testing.T) {
	d := newRuleDB(t)
	set := d.ruleSet("tolerant")
	v := d.approvedVersion(set, 1, tolRulesJSON, digestA)
	base := func(override string) error {
		// Insert a full pin, then the override is applied via a CTE-free approach: build SQL with substitutions.
		sql := `INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id, rule_version, rules_sha256, resolution_date, pinned_by,
			tol_policy_id, tol_policy_version, tol_metric, tol_context, tol_absolute, tol_percentage, tol_percentage_base, tol_date_days, tol_date_basis, tol_currency,
			tol_permitted_contexts, tol_effective_from, tol_approved_by, tol_approved_at, tol_resolved_as_of, tol_digest)
			VALUES ($1, $2, $3, $4, $5, 1, $6, '2026-12-03', 'b', $7, 2, 'BANK_RECON_DATE', 'BANK_RECONCILIATION_MATCHING', '0', '0', 'TRANSACTION_AMOUNT', 3, 'CALENDAR', 'USD',
			ARRAY['BANK_RECONCILIATION_MATCHING'], '2026-11-01', 'ap', now(), '2026-12-03', '` + digestB + `')`
		sql = strings.NewReplacer(strings.Split(override, "=>")[0], strings.Split(override, "=>")[1]).Replace(sql)
		return d.exec(sql, d.run("DRAFT"), d.tenant, d.entity, set, v, digestA, uuid.NewString())
	}
	require.NoError(t, base("'CALENDAR'=>'CALENDAR'"))
	requireDBRefuses(t, base("'CALENDAR'=>'BUSINESS'"), "pin_tolerance_sane")
	requireDBRefuses(t, base("TRANSACTION_AMOUNT', 3=>TRANSACTION_AMOUNT', -1"), "pin_tolerance_sane")
	requireDBRefuses(t, base("ARRAY['BANK_RECONCILIATION_MATCHING']=>ARRAY['OTHER']"), "pin_tolerance_sane")
	requireDBRefuses(t, base("ARRAY['BANK_RECONCILIATION_MATCHING']=>ARRAY[]::text[]"), "pin_tolerance_sane")
	requireDBRefuses(t, base("'2026-11-01'=>'2026-12-04'"), "pin_tolerance_sane")                               // effective after the resolution date
	requireDBRefuses(t, base("'2026-12-03', '"+digestB+"'=>'2026-12-02', '"+digestB+"'"), "pin_tolerance_sane") // resolved as_of != resolution date
	requireDBRefuses(t, base("'"+digestB+"')=>'xyz')"), "pin_tolerance_sane")
	// The tolerance named in the pin is the one the rules reference.
	requireDBRefuses(t, base("'BANK_RECON_DATE'=>'OTHER_METRIC'"), "metric or context differs")
}
