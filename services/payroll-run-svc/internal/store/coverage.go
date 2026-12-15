package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// CoverageRow is what is registered for one jurisdiction, as stored.
type CoverageRow struct {
	JurisdictionID string `json:"jurisdiction_id"`
	// ManifestCount is every registered rule manifest for the jurisdiction.
	ManifestCount int `json:"manifest_count"`
	// EffectiveManifests are those in force on the as-of date.
	EffectiveManifests int      `json:"effective_manifests"`
	LatestVersion      string   `json:"latest_version,omitempty"`
	EarliestEffective  string   `json:"earliest_effective_from,omitempty"`
	SourceSystems      []string `json:"source_systems"`
	// RunCount is runs created for the jurisdiction (the run's jurisdiction_code).
	RunCount int `json:"run_count"`
}

// ListCoverage returns one row per jurisdiction that has a registered rule
// manifest or a run, as of the given date (YYYY-MM-DD).
func (s *PgStore) ListCoverage(ctx context.Context, asOf string) ([]CoverageRow, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	byJ := map[string]*CoverageRow{}
	get := func(j string) *CoverageRow {
		if r, ok := byJ[j]; ok {
			return r
		}
		r := &CoverageRow{JurisdictionID: j, SourceSystems: []string{}}
		byJ[j] = r
		return r
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `
			SELECT jurisdiction_id,
			       count(*),
			       count(*) FILTER (WHERE effective_from <= $2::date AND (effective_to IS NULL OR effective_to > $2::date)),
			       (array_agg(manifest_version ORDER BY effective_from DESC, created_at DESC))[1],
			       min(effective_from)::text,
			       array_agg(DISTINCT source_system_id)
			FROM wfp_payroll_rule_manifests
			WHERE tenant_id = $1
			GROUP BY jurisdiction_id`, tenantID, asOf)
		if e != nil {
			return e
		}
		for rows.Next() {
			var j, latest, earliest string
			var n, eff int
			var srcs []string
			if e := rows.Scan(&j, &n, &eff, &latest, &earliest, &srcs); e != nil {
				rows.Close()
				return e
			}
			r := get(j)
			r.ManifestCount, r.EffectiveManifests = n, eff
			r.LatestVersion, r.EarliestEffective = latest, earliest
			if srcs != nil {
				r.SourceSystems = srcs
			}
		}
		rows.Close()
		if e := rows.Err(); e != nil {
			return e
		}
		runs, e := tx.Query(ctx, `
			SELECT COALESCE(NULLIF(jurisdiction_code,''), 'UNSPECIFIED'), count(*)
			FROM payroll_runs WHERE tenant_id = $1 GROUP BY 1`, tenantID)
		if e != nil {
			return e
		}
		defer runs.Close()
		for runs.Next() {
			var j string
			var n int
			if e := runs.Scan(&j, &n); e != nil {
				return e
			}
			get(j).RunCount = n
		}
		return runs.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]CoverageRow, 0, len(byJ))
	for _, r := range byJ {
		out = append(out, *r)
	}
	return out, nil
}
