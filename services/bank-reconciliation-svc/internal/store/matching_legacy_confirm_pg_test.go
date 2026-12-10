//go:build integration

package store_test

// BR-04a safety gap: an EXACT_AMOUNT_DATE pass can only PROPOSE. These tests
// build a version "approved under the old validator" (CONFIRM on that pass,
// correctly sealed, written by raw SQL because the service no longer lets
// anyone publish it) and prove that it still loads, pins and verifies, that it
// can never confirm a match at execution, that its EXACT_KEY pass is
// unaffected, and that no caller-supplied value can change any of that.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const (
	legacyConfirmRulesJSON = `{"schema":1,"passes":[` +
		`{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["reference","amount","currency"]},` +
		`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}],"ambiguity":"LEAVE_UNMATCHED"}`
	// What the previous validator sealed for it: SHA-256 of this canonical form (key list sorted).
	legacyConfirmCanonical = `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},` +
		`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"CONFIRM"}],"ambiguity":"LEAVE_UNMATCHED"}`
)

func legacyDigest() string {
	sum := sha256.Sum256([]byte(legacyConfirmCanonical))
	return hex.EncodeToString(sum[:])
}

// legacyApprovedSet writes the set and its approved version directly.
func legacyApprovedSet(x *rfx) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion) {
	x.t.Helper()
	d := &ruleDB{t: x.t, tenant: x.tenant, entity: x.entity, ctx: context.Background()}
	setID := d.ruleSet("legacy")
	d.approvedVersion(setID, 1, legacyConfirmRulesJSON, legacyDigest())
	set, versions, err := x.st.GetMatchingRuleSet(x.ctx, x.tenant, setID)
	require.NoError(x.t, err, "a version approved under the old validator must still load")
	require.Len(x.t, versions, 1)
	return set, &versions[0]
}

func (e *efx) legacyRow() (rules, digest string, approvedBy *string) {
	e.t.Helper()
	require.NoError(e.t, testPool.QueryRow(context.Background(),
		`SELECT rules::text, rules_sha256, approved_by FROM matching_rule_versions WHERE rule_version_id = $1`, e.pin.RuleVersionID).
		Scan(&rules, &digest, &approvedBy))
	return
}

func TestLegacyConfirm_ApprovedVersionLoadsPinsAndOnlyProposes(t *testing.T) {
	e := newEFXFrom(t, legacyApprovedSet)
	require.Equal(t, legacyDigest(), e.pin.RulesSHA256, "the pin carries the sealed digest")
	rulesBefore, digestBefore, approverBefore := e.legacyRow()

	// The amount-and-date pass is CONFIRM in the stored text, and still only proposes.
	g, created, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.MatchGroupProposed, g.Status)
	require.Equal(t, domain.MatchMethodAutomatic, g.Method)
	require.Nil(t, g.DecidedByPrincipalID, "no decider yet: a human decides")
	require.Nil(t, g.DecidedAt)
	require.Equal(t, engineID, *g.ExecutedByPrincipalID)
	require.Equal(t, "preparer-1", g.ProposedByPrincipalID)

	l, err := e.st.GetStatementLine(e.ctx, e.receipt.LineID)
	require.NoError(t, err)
	require.Equal(t, domain.StatementLineStatusPendingConfirmation, l.Status, "the line stays PENDING_CONFIRMATION")
	require.Nil(t, l.MatchedByPrincipalID)
	require.Nil(t, l.MatchedAt)
	require.Equal(t, 1, e.events(g.MatchGroupID, "match-group.created"))
	require.Equal(t, 0, e.events(e.receipt.LineID, "matched"), "a proposal emits no per-line matched event")

	// The human checker decides; the preparer and the engine cannot.
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "preparer-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, engineID)
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	confirmed, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.Equal(t, "checker-1", *confirmed.DecidedByPrincipalID)

	// The same legacy version's EXACT_KEY pass keeps its CONFIRM behaviour.
	k, created, err := e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.spare.LineID}, jref(e.j3, "5000")))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.MatchGroupConfirmed, k.Status)
	require.Nil(t, k.DecidedByPrincipalID, "rule-confirmed: no human decider")
	require.Equal(t, 1, e.events(e.spare.LineID, "matched"))

	// Nothing about the immutable approved version changed.
	rulesAfter, digestAfter, approverAfter := e.legacyRow()
	require.Equal(t, rulesBefore, rulesAfter)
	require.Equal(t, digestBefore, digestAfter)
	require.Equal(t, approverBefore, approverAfter)
}

// The effective action is read from the pinned rules, never from the request:
// EngineMatch has no field that could carry one, and the fields a caller does
// supply cannot turn the pass into a confirming one.
func TestLegacyConfirm_CallerCannotBypassTheGuard(t *testing.T) {
	var fields []string
	typ := reflect.TypeOf(domain.EngineMatch{})
	for i := 0; i < typ.NumField(); i++ {
		fields = append(fields, typ.Field(i).Name)
	}
	sort.Strings(fields)
	// FromWindow (BR-04c, reviewed) only selects where the counterpart is read from; it is refused unless it agrees with the
	// pinned pass kind in both directions, so it cannot turn any pass into a confirming one.
	require.Equal(t, []string{"Confidence", "FromWindow", "LineIDs", "PassID", "Refs", "RuleVersionID", "RulesSHA256"}, fields,
		"a new EngineMatch field must be reviewed: none may carry an action, status, method or decider")

	e := newEFXFrom(t, legacyApprovedSet)
	for name, m := range map[string]domain.EngineMatch{
		"the exact-key class on the amount-date pass": e.match("AMTDATE", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j1, "5000")),
		"a padded pass id":                            e.match(" AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")),
		"a lower-case pass id":                        e.match("amtdate", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")),
		"another rule version": func() domain.EngineMatch {
			m := e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000"))
			m.RuleVersionID = e.pin.RuleSetID
			return m
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			g, _, err := e.record(m)
			require.Error(t, err)
			require.Nil(t, g)
			require.Equal(t, 0, e.allGroups())
			require.Equal(t, "UNMATCHED", e.lineStatus(e.receipt.LineID))
		})
	}
}

// A tampered historical version is still caught: the relaxed loader verifies
// the same sealed digest.
func TestLegacyConfirm_TamperedHistoricalVersionIsStillRefused(t *testing.T) {
	x := newRFX(t)
	set, v := legacyApprovedSet(x)
	tamper(t, v.RuleVersionID)
	_, _, err := x.bind(x.run().RunID, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrMatchingRulesIntegrity)
}

// A DRAFT written under the old validator cannot become approved, and is left
// exactly as it was.
func TestLegacyConfirm_DraftWithConfirmCannotBeApproved(t *testing.T) {
	x := newRFX(t)
	d := &ruleDB{t: t, tenant: x.tenant, entity: x.entity, ctx: context.Background()}
	setID := d.ruleSet("legacy-draft")
	versionID, err := d.version(setID, 1, legacyConfirmRulesJSON, legacyDigest(), "2026-01-01")
	require.NoError(t, err)

	_, err = x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, setID, 1, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrInvalidMatchingRules)

	var approvedBy *string
	var rules, digest string
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT approved_by, rules::text, rules_sha256 FROM matching_rule_versions WHERE rule_version_id = $1`, versionID).Scan(&approvedBy, &rules, &digest))
	require.Nil(t, approvedBy, "still a draft")
	require.Equal(t, legacyDigest(), digest, "content and seal untouched")
	require.Equal(t, 0, x.events(versionID, "matching-rules.approved"))
	// It still reads, so the owner can see what to replace.
	_, versions, err := x.st.GetMatchingRuleSet(x.ctx, x.tenant, setID)
	require.NoError(t, err)
	require.Equal(t, "DRAFT", versions[0].Status)
}

// No new version can be published with CONFIRM on that pass, however it arrives.
func TestLegacyConfirm_PublishingIsRefused(t *testing.T) {
	x := newRFX(t)
	confirming := domain.MatchingRules{Schema: 1, Ambiguity: domain.AmbiguityLeaveUnmatched, Passes: []domain.MatchingPass{
		{ID: "AMTDATE", Kind: domain.PassExactAmountDate, Action: domain.PassActionConfirm}}}

	_, _, err := x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), domain.CreateMatchingRuleSetRequest{
		LegalEntityID: x.entity, Name: "new", Rules: confirming, Reason: "r"})
	require.ErrorIs(t, err, domain.ErrInvalidMatchingRules)
	require.Equal(t, 0, x.count(`SELECT COUNT(*) FROM matching_rule_sets WHERE tenant_id = $1`, x.tenant), "nothing written")

	set, _ := x.newSet("ok", exactRulesJSON, "2026-01-01")
	one := int64(1)
	_, err = x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: confirming, Reason: "r"})
	require.ErrorIs(t, err, domain.ErrInvalidMatchingRules)
	require.Equal(t, 1, x.count(`SELECT COUNT(*) FROM matching_rule_versions WHERE rule_set_id = $1`, set.RuleSetID))
}
