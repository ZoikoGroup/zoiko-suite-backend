package store

import (
	"context"
	"time"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
)

// ObligationRuleCandidates reads, for one jurisdiction code and obligation code, every PUBLISHED obligation rule with the
// provenance the registry holds for it (regime code, the interpretation's approver, the cited sources). It also reports how
// many jurisdictions carry the code. It only reads: draft rules are never returned, and nothing is written.
func (s *PgStore) ObligationRuleCandidates(ctx context.Context, jurisdictionCode, obligationCode string) (int, []domain.RuleCandidate, error) {
	var jurisdictions int
	if err := s.db(ctx).QueryRow(ctx, `SELECT COUNT(*) FROM jurisdictions WHERE jurisdiction_code=$1`, jurisdictionCode).Scan(&jurisdictions); err != nil {
		return 0, nil, s.registryFail("ObligationRuleCandidates jurisdictions", err, nil)
	}
	if jurisdictions != 1 {
		return jurisdictions, nil, nil
	}
	rows, err := s.db(ctx).Query(ctx, `SELECT o.obligation_rule_id::text FROM obligation_rules o JOIN jurisdictions j USING (jurisdiction_id)
		WHERE j.jurisdiction_code=$1 AND o.obligation_code=$2 AND o.status='PUBLISHED' ORDER BY o.rule_version, o.obligation_rule_id`, jurisdictionCode, obligationCode)
	if err != nil {
		return 0, nil, s.registryFail("ObligationRuleCandidates list", err, nil)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, nil, s.registryFail("ObligationRuleCandidates scan", err, nil)
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]domain.RuleCandidate, 0, len(ids))
	for _, id := range ids {
		rec, err := s.GetObligationRule(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		c := domain.RuleCandidate{RuleID: rec.ObligationRuleID, JurisdictionID: rec.JurisdictionID, JurisdictionCode: jurisdictionCode, ObligationCode: rec.ObligationCode,
			RuleVersion: rec.RuleVersion, SchemaVersion: rec.SchemaVersion, EffectiveFrom: rec.EffectiveFrom, DeadlineSpec: rec.DeadlineSpec, PublishedAt: rec.PublishedAt}
		if rec.EffectiveTo != nil {
			c.EffectiveTo = *rec.EffectiveTo
		}
		if rec.AnchorPrecision != nil {
			c.AnchorPrecision = *rec.AnchorPrecision
		}
		if rec.PublishedBy != nil {
			c.PublishedBy = *rec.PublishedBy
		}
		if rec.RegimeID != nil {
			if err := s.db(ctx).QueryRow(ctx, `SELECT regime_code FROM regulatory_regimes WHERE regime_id::text=$1`, *rec.RegimeID).Scan(&c.RegimeCode); err != nil {
				return 0, nil, s.registryFail("ObligationRuleCandidates regime", err, nil)
			}
		}
		if rec.InterpretationID != nil {
			var by *string
			var at *time.Time
			if err := s.db(ctx).QueryRow(ctx, `SELECT approved_by_principal_id, approved_at FROM interpretation_records WHERE interpretation_id::text=$1 AND status='APPROVED'`,
				*rec.InterpretationID).Scan(&by, &at); err == nil {
				if by != nil {
					c.InterpretationApprover = *by
				}
				c.InterpretationApprovedAt = at
			}
		}
		srcRows, err := s.db(ctx).Query(ctx, `SELECT rs.source_id::text, rs.authority, rs.title, COALESCE(rs.official_identifier,'') FROM obligation_rule_sources l
			JOIN regulatory_sources rs USING (source_id) WHERE l.obligation_rule_id::text=$1 ORDER BY rs.source_id`, id)
		if err != nil {
			return 0, nil, s.registryFail("ObligationRuleCandidates sources", err, nil)
		}
		for srcRows.Next() {
			var src domain.RuleSourceRef
			if err := srcRows.Scan(&src.SourceID, &src.Authority, &src.Title, &src.OfficialIdentifier); err != nil {
				srcRows.Close()
				return 0, nil, s.registryFail("ObligationRuleCandidates source scan", err, nil)
			}
			c.Sources = append(c.Sources, src)
		}
		srcRows.Close()
		out = append(out, c)
	}
	return jurisdictions, out, nil
}

// ObligationRulePack returns the latest RELEASED pack version that contains the rule, or nil when none does (a schema-v2
// rule cannot yet be compiled into a pack, so this is nil for every v2 rule today).
func (s *PgStore) ObligationRulePack(ctx context.Context, ruleID string) (*domain.PackRelease, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT p.pack_ref, v.version, v.pack_version_id::text FROM pack_version_obligations po
		JOIN jurisdiction_pack_versions v USING (pack_version_id) JOIN jurisdiction_packs p USING (pack_id)
		WHERE po.obligation_rule_id::text=$1 AND v.status='RELEASED' ORDER BY v.created_at DESC, v.pack_version_id LIMIT 1`, ruleID)
	if err != nil {
		return nil, s.registryFail("ObligationRulePack", err, nil)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, nil
	}
	var pr domain.PackRelease
	if err := rows.Scan(&pr.PackRef, &pr.Version, &pr.PackVersionID); err != nil {
		return nil, s.registryFail("ObligationRulePack scan", err, nil)
	}
	return &pr, nil
}
