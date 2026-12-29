//go:build integration

package store_test

// BR-04a, database layer: the identity of an automatic match. Raw SQL: these
// are the rules the database enforces however the row got there.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type autoFx struct {
	*ruleDB
	set, version, run string
}

// newAutoFx builds an approved rule version pinned to a run that has since moved on
// to RUNNING (matching happens on a frozen run).
func newAutoFx(t *testing.T) *autoFx {
	d := newRuleDB(t)
	set := d.ruleSet("main")
	v := d.approvedVersion(set, 1, exactRulesJSON, digestA)
	run := d.run("DRAFT")
	require.NoError(t, d.pin(run, set, v, 1, digestA, false))
	require.NoError(t, d.exec(`UPDATE reconciliation_runs SET status = 'RUNNING' WHERE run_id = $1`, run))
	return &autoFx{ruleDB: d, set: set, version: v, run: run}
}

// group inserts a group with the given method/status and explicit identity columns.
type grp struct {
	method, status, proposedBy                string
	decidedBy, executedBy, passID, confidence any
	runID, versionID, digest                  any
	entity                                    string
}

func (f *autoFx) auto() grp {
	return grp{method: "AUTOMATIC", status: "CONFIRMED", proposedBy: "preparer-1", decidedBy: nil, executedBy: "engine-svc",
		passID: "EXACT1", confidence: "EXACT_KEY", runID: f.run, versionID: f.version, digest: digestA, entity: f.entity}
}

func (f *autoFx) insert(g grp) error {
	var decidedAt any
	if g.status != "PROPOSED" {
		decidedAt = "2026-12-03T10:00:00Z"
	}
	return f.exec(`INSERT INTO bank_match_groups (tenant_id, legal_entity_id, bank_account_id, status, method, book_ref_type, currency,
		bank_total, book_total, difference, proposed_by_principal_id, proposed_at, decided_by_principal_id, decided_at,
		executed_by_principal_id, run_id, rule_version_id, rules_sha256, pass_id, confidence)
		VALUES ($1, $2::uuid, $3, $4, $5, 'JOURNAL', 'EUR', 10, 10, 0, $6, now(), $7, $8::timestamptz, $9, $10::uuid, $11::uuid, $12, $13, $14)`,
		f.tenant, g.entity, uuid.NewString(), g.status, g.method, g.proposedBy, g.decidedBy, decidedAt,
		g.executedBy, g.runID, g.versionID, g.digest, g.passID, g.confidence)
}

func TestAutoDB_RuleConfirmedAutomaticGroupNeedsNoHumanChecker(t *testing.T) {
	f := newAutoFx(t)
	require.NoError(t, f.insert(f.auto()))
}

func TestAutoDB_ManualMethodsCannotCarryAutomaticProvenance(t *testing.T) {
	f := newAutoFx(t)
	for _, method := range []string{"DIRECT", "MAKER_CHECKER", "LEGACY"} {
		t.Run(method+" with executor", func(t *testing.T) {
			g := f.auto()
			g.method, g.decidedBy, g.runID, g.versionID, g.digest, g.passID, g.confidence = method, "checker-1", nil, nil, nil, nil, nil
			requireDBRefuses(t, f.insert(g), "bank_match_groups_automatic_identity")
		})
		t.Run(method+" with run and rules", func(t *testing.T) {
			g := f.auto()
			g.method, g.decidedBy, g.executedBy = method, "checker-1", nil
			requireDBRefuses(t, f.insert(g), "bank_match_groups_automatic_identity")
		})
	}
}

func TestAutoDB_AutomaticGroupNeedsFullProvenance(t *testing.T) {
	f := newAutoFx(t)
	for name, mutate := range map[string]func(g *grp){
		"no executor":    func(g *grp) { g.executedBy = nil },
		"blank executor": func(g *grp) { g.executedBy = "  " },
		"no run":         func(g *grp) { g.runID = nil },
		"no rule":        func(g *grp) { g.versionID = nil },
		"no digest":      func(g *grp) { g.digest = nil },
		"no pass":        func(g *grp) { g.passID = nil },
		"no confidence":  func(g *grp) { g.confidence = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := f.auto()
			mutate(&g)
			require.Error(t, f.insert(g))
		})
	}
	g := f.auto()
	g.confidence = "CERTAIN"
	requireDBRefuses(t, f.insert(g), "bank_match_groups_confidence")
}

func TestAutoDB_AutomaticGroupMustMatchTheRunsPin(t *testing.T) {
	f := newAutoFx(t)
	// A different digest than the pin's.
	g := f.auto()
	g.digest = digestB
	requireDBRefuses(t, f.insert(g), "fk_bank_match_groups_pin")
	// A different rule version than the pin's.
	other := f.approvedVersion(f.set, 2, exactRulesJSON, digestB)
	g = f.auto()
	g.versionID, g.digest = other, digestB
	requireDBRefuses(t, f.insert(g), "fk_bank_match_groups_pin")
	// A run with no pin at all.
	g = f.auto()
	g.runID = seedRun(t, f.tenant, f.entity, uuid.NewString(), "2026-11-30", "RUNNING", nil, nil)
	requireDBRefuses(t, f.insert(g), "fk_bank_match_groups_pin")
}

func TestAutoDB_AutomaticGroupOnlyOnARunThatCanStillChange(t *testing.T) {
	f := newAutoFx(t)
	// A run that can still change accepts an automatic group.
	require.NoError(t, f.exec(`UPDATE reconciliation_runs SET status = 'EXCEPTIONS_OPEN' WHERE run_id = $1`, f.run))
	require.NoError(t, f.insert(f.auto()))
	// BR-17a (migration 000026): CERTIFIED only moves to SUPERSEDED and SUPERSEDED is terminal, so the
	// statuses are walked in an order the lifecycle allows, ending on the two that may not be left.
	for _, status := range []string{"DRAFT", "FAILED", "CERTIFIED", "SUPERSEDED"} {
		t.Run(status, func(t *testing.T) {
			require.NoError(t, f.exec(`UPDATE reconciliation_runs SET status = $2 WHERE run_id = $1`, f.run, status))
			requireDBRefuses(t, f.insert(f.auto()), "cannot be recorded on a")
		})
	}
}

func TestAutoDB_AutomaticGroupInTheRunsEntityOnly(t *testing.T) {
	f := newAutoFx(t)
	g := f.auto()
	g.entity = uuid.NewString()
	requireDBRefuses(t, f.insert(g), "legal entity of its run")
}

func TestAutoDB_DecisionRequiresAHumanCheckerExceptForRuleConfirmed(t *testing.T) {
	f := newAutoFx(t)
	// A manual confirmed group without a decider: refused, exactly as before.
	g := f.auto()
	g.method, g.executedBy, g.runID, g.versionID, g.digest, g.passID, g.confidence = "DIRECT", nil, nil, nil, nil, nil, nil
	requireDBRefuses(t, f.insert(g), "bank_match_groups_decision")
	// An automatic REJECTED group needs a human too.
	g = f.auto()
	g.status = "REJECTED"
	requireDBRefuses(t, f.insert(g), "bank_match_groups_decision")
	// A proposed group has no decision at all.
	g = f.auto()
	g.status, g.decidedBy = "PROPOSED", "checker-1"
	requireDBRefuses(t, f.insert(g), "bank_match_groups_decision")
}

func TestAutoDB_HumanCheckerIsNeitherPreparerNorEngine(t *testing.T) {
	f := newAutoFx(t)
	// preparer == checker on an automatic group
	g := f.auto()
	g.decidedBy = "preparer-1"
	requireDBRefuses(t, f.insert(g), "bank_match_groups_maker_checker")
	// engine == checker
	g = f.auto()
	g.decidedBy = "engine-svc"
	requireDBRefuses(t, f.insert(g), "bank_match_groups_maker_checker")
	// a different human is fine
	g = f.auto()
	g.decidedBy = "checker-1"
	require.NoError(t, f.insert(g))
}

func TestAutoDB_ProposedAutomaticGroupConfirmedByAHuman(t *testing.T) {
	f := newAutoFx(t)
	g := f.auto()
	g.status = "PROPOSED"
	require.NoError(t, f.insert(g))
	var id string
	require.NoError(t, testPool.QueryRow(f.ctx, `SELECT match_group_id::text FROM bank_match_groups WHERE tenant_id = $1 AND status = 'PROPOSED'`, f.tenant).Scan(&id))
	confirm := func(by string) error {
		return f.exec(`UPDATE bank_match_groups SET status = 'CONFIRMED', decided_by_principal_id = $2, decided_at = now() WHERE match_group_id = $1`, id, by)
	}
	requireDBRefuses(t, confirm("preparer-1"), "bank_match_groups_maker_checker")
	requireDBRefuses(t, confirm("engine-svc"), "bank_match_groups_maker_checker")
	require.NoError(t, confirm("checker-1"))
}

func TestAutoDB_AutomaticIdentityIsImmutable(t *testing.T) {
	f := newAutoFx(t)
	require.NoError(t, f.insert(f.auto()))
	var id string
	require.NoError(t, testPool.QueryRow(f.ctx, `SELECT match_group_id::text FROM bank_match_groups WHERE tenant_id = $1`, f.tenant).Scan(&id))
	for name, set := range map[string]string{
		"executor":   `executed_by_principal_id = 'someone'`,
		"pass":       `pass_id = 'OTHER'`,
		"confidence": `confidence = 'LOW'`,
		"digest":     `rules_sha256 = '` + digestB + `'`,
	} {
		t.Run(name, func(t *testing.T) {
			requireDBRefuses(t, f.exec(`UPDATE bank_match_groups SET `+set+` WHERE match_group_id = $1`, id), "immutable")
		})
	}
	// Reversal remains possible, as for any confirmed group.
	require.NoError(t, f.exec(`UPDATE bank_match_groups SET status = 'REVERSED', reversed_by_principal_id = 'rev-1', reversed_at = now(), reversal_reason = 'wrong' WHERE match_group_id = $1`, id))
}

func TestAutoDB_ExistingManualRulesUnchanged(t *testing.T) {
	f := newAutoFx(t)
	// A normal maker-checker group: proposer cannot decide.
	g := grp{method: "MAKER_CHECKER", status: "CONFIRMED", proposedBy: "maker-1", decidedBy: "maker-1", entity: f.entity}
	requireDBRefuses(t, f.insert(g), "bank_match_groups_maker_checker")
	g.decidedBy = "checker-1"
	require.NoError(t, f.insert(g))
	// DIRECT: decided by the actor, no separate checker needed.
	g = grp{method: "DIRECT", status: "CONFIRMED", proposedBy: "actor-1", decidedBy: "actor-1", entity: f.entity}
	require.NoError(t, f.insert(g))
}
