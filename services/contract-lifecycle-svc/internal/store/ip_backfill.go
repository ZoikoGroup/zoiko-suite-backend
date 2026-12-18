package store

import (
	"context"
	"errors"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// IPBackfillStore brings IP assets created before the newer register model up to its shape. It is tenant-scoped
// (the tenant comes from the request context), idempotent (an asset with a mark for the current version is left
// alone) and never invents data: what it cannot derive from the asset itself is marked UNVERIFIED or NOT_CHECKED.
type IPBackfillStore interface {
	// BackfillIPAsset backfills one asset. created is false when the asset already carried a mark for this version,
	// in which case that mark is returned and nothing is written.
	BackfillIPAsset(ctx context.Context, assetID, reason, today string, au Audit) (mark *domain.IPBackfillMark, created bool, err error)
	// BackfillIPAssets backfills up to r.Limit of the legal entity's unmarked assets, oldest first.
	BackfillIPAssets(ctx context.Context, r domain.BackfillIPAssetsRequest, today string, au Audit) (*domain.IPBackfillResult, error)
	GetIPBackfillMark(ctx context.Context, assetID string) (*domain.IPBackfillMark, error)
	IPBackfillStatus(ctx context.Context, legalEntityID string) (*domain.IPBackfillStatus, error)
}

var _ IPBackfillStore = (*PgStore)(nil)

var territoryCodeRe = regexp.MustCompile(`^[A-Z]{2}$`)

const backfillMarkColumns = `mark_id, asset_id, backfill_version, territory_basis, COALESCE(territory_id,''), ownership_status, classes_status,
	territory_code_check, office_register_check, reason, backfilled_by, backfilled_at`

func scanBackfillMark(r pgx.Row) (*domain.IPBackfillMark, error) {
	var m domain.IPBackfillMark
	if err := r.Scan(&m.MarkID, &m.AssetID, &m.BackfillVersion, &m.TerritoryBasis, &m.TerritoryID, &m.OwnershipStatus, &m.ClassesStatus,
		&m.TerritoryCodeCheck, &m.OfficeRegisterCheck, &m.Reason, &m.BackfilledBy, &m.BackfilledAt); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *PgStore) GetIPBackfillMark(ctx context.Context, assetID string) (*domain.IPBackfillMark, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := scanBackfillMark(tx.QueryRow(ctx, `SELECT `+backfillMarkColumns+` FROM ip_backfill_marks
		WHERE asset_id = $1 AND tenant_id = $2 ORDER BY backfill_version DESC LIMIT 1`, assetID, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

func (s *PgStore) BackfillIPAsset(ctx context.Context, assetID, reason, today string, au Audit) (*domain.IPBackfillMark, bool, error) {
	return s.backfillOne(ctx, assetID, reason, today, au, false)
}

// backfillOne does one asset in its own transaction under the asset's row lock. With dryRun it does everything and
// rolls back, so the mark it returns is what a real run would write.
func (s *PgStore) backfillOne(ctx context.Context, assetID, reason, today string, au Audit, dryRun bool) (*domain.IPBackfillMark, bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, assetID, today)
	if err != nil {
		return nil, false, err
	}
	if m, err := scanBackfillMark(tx.QueryRow(ctx, `SELECT `+backfillMarkColumns+` FROM ip_backfill_marks
		WHERE asset_id = $1 AND tenant_id = $2 AND backfill_version = $3`, a.AssetID, a.TenantID, domain.IPBackfillVersion)); err == nil {
		return m, false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}

	var territories, ownership, classes int
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ip_asset_territories WHERE asset_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM ip_ownership WHERE asset_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM ip_asset_classes WHERE asset_id = $1 AND tenant_id = $2)`, a.AssetID, a.TenantID).Scan(&territories, &ownership, &classes); err != nil {
		return nil, false, err
	}

	mark := domain.IPBackfillMark{MarkID: "ipb-" + uuid.NewString(), AssetID: a.AssetID, BackfillVersion: domain.IPBackfillVersion,
		TerritoryCodeCheck: domain.NotChecked, OfficeRegisterCheck: domain.NotChecked, Reason: reason, BackfilledBy: au.ActorID,
		OwnershipStatus: "UNVERIFIED", ClassesStatus: "UNVERIFIED"}
	if ownership > 0 {
		mark.OwnershipStatus = "RECORDED"
	}
	switch {
	case classes > 0:
		mark.ClassesStatus = "RECORDED"
	case !domain.PriorityApplies(a.IPType): // classes are a patent, trademark and design notion
		mark.ClassesStatus = "NOT_APPLICABLE"
	}

	var terr *domain.IPTerritory
	switch {
	case territories > 0:
		mark.TerritoryBasis = domain.BackfillTerritoryAlready
	case a.Status.Final():
		mark.TerritoryBasis = domain.BackfillTerritoryAssetFinal
	case a.Jurisdiction == "":
		mark.TerritoryBasis = domain.BackfillTerritoryNoJurisdiction
	case !territoryCodeRe.MatchString(a.Jurisdiction):
		mark.TerritoryBasis = domain.BackfillTerritoryNotACode
	default:
		// Only what the asset itself carries: GRANTED needs its registration number and date, FILED its application
		// number and filing date; anything else is a CLAIMED territory with no reference.
		status, ref, on := "CLAIMED", "", ""
		switch {
		case a.Status == domain.IPRegistered && a.RegistrationNo != "" && a.RegisteredOn != "":
			status, ref, on = "GRANTED", a.RegistrationNo, a.RegisteredOn
		case a.ApplicationNo != "" && a.FiledOn != "":
			status, ref, on = "FILED", a.ApplicationNo, a.FiledOn
		}
		terr, err = scanTerritory(tx.QueryRow(ctx, `INSERT INTO ip_asset_territories
			(territory_id, tenant_id, asset_id, territory, status, status_on, reference_no, created_by, code_check, origin)
			VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::date,NULLIF($7,''),$8,'NOT_CHECKED','BACKFILL') RETURNING `+territoryColumns,
			"ipt-"+uuid.NewString(), a.TenantID, a.AssetID, a.Jurisdiction, status, on, ref, au.ActorID))
		if err != nil {
			return nil, false, err
		}
		mark.TerritoryBasis, mark.TerritoryID = domain.BackfillTerritoryDerived, terr.TerritoryID
	}

	if err := tx.QueryRow(ctx, `INSERT INTO ip_backfill_marks (mark_id, tenant_id, asset_id, backfill_version, territory_basis, territory_id,
		ownership_status, classes_status, reason, backfilled_by) VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10) RETURNING backfilled_at`,
		mark.MarkID, a.TenantID, a.AssetID, mark.BackfillVersion, mark.TerritoryBasis, mark.TerritoryID, mark.OwnershipStatus,
		mark.ClassesStatus, reason, au.ActorID).Scan(&mark.BackfilledAt); err != nil {
		return nil, false, err
	}
	if terr != nil {
		if err := ipEmit(ctx, tx, a, "ip.territory_added", au, map[string]interface{}{"territory_id": terr.TerritoryID, "territory": terr.Territory,
			"status": terr.Status, "reference_no": terr.ReferenceNo, "code_check": terr.CodeCheck, "origin": "BACKFILL",
			"derived_from": "ip_assets.jurisdiction"}); err != nil {
			return nil, false, err
		}
	}
	if err := ipEmit(ctx, tx, a, "ip.backfilled", au, map[string]interface{}{"backfill_version": mark.BackfillVersion, "reason": reason,
		"territory_basis": mark.TerritoryBasis, "territory_id": mark.TerritoryID, "ownership_status": mark.OwnershipStatus,
		"classes_status": mark.ClassesStatus, "territory_code_check": mark.TerritoryCodeCheck, "office_register_check": mark.OfficeRegisterCheck}); err != nil {
		return nil, false, err
	}
	if dryRun {
		return &mark, true, nil // the deferred rollback discards it
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return &mark, true, nil
}

func (s *PgStore) BackfillIPAssets(ctx context.Context, r domain.BackfillIPAssetsRequest, today string, au Audit) (*domain.IPBackfillResult, error) {
	ids, err := s.unmarkedIPAssets(ctx, r.LegalEntityID, r.Limit)
	if err != nil {
		return nil, err
	}
	res := &domain.IPBackfillResult{BackfillVersion: domain.IPBackfillVersion, DryRun: r.DryRun, Assets: []domain.IPBackfillMark{}}
	for _, id := range ids {
		m, created, err := s.backfillOne(ctx, id, r.Reason, today, au, r.DryRun)
		if err != nil {
			return res, err
		}
		if created {
			res.Processed++
			res.Assets = append(res.Assets, *m)
		}
	}
	rem, err := s.countUnmarked(ctx, r.LegalEntityID)
	if err != nil {
		return res, err
	}
	res.Remaining = rem
	return res, nil
}

const unmarkedWhere = `FROM ip_assets a WHERE a.tenant_id = $1 AND a.legal_entity_id = $2
	AND NOT EXISTS (SELECT 1 FROM ip_backfill_marks m WHERE m.tenant_id = a.tenant_id AND m.asset_id = a.asset_id AND m.backfill_version = $3)`

func (s *PgStore) unmarkedIPAssets(ctx context.Context, entity string, limit int) ([]string, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT a.asset_id `+unmarkedWhere+` ORDER BY a.created_at, a.asset_id LIMIT $4`,
		middleware.GetTenantID(ctx), entity, domain.IPBackfillVersion, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PgStore) countUnmarked(ctx context.Context, entity string) (int, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	err = tx.QueryRow(ctx, `SELECT count(*) `+unmarkedWhere, middleware.GetTenantID(ctx), entity, domain.IPBackfillVersion).Scan(&n)
	return n, err
}

func (s *PgStore) IPBackfillStatus(ctx context.Context, legalEntityID string) (*domain.IPBackfillStatus, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	st := domain.IPBackfillStatus{BackfillVersion: domain.IPBackfillVersion}
	if err := tx.QueryRow(ctx, `SELECT count(*), count(m.mark_id),
		count(*) FILTER (WHERE m.ownership_status = 'UNVERIFIED'), count(*) FILTER (WHERE m.classes_status = 'UNVERIFIED')
		FROM ip_assets a LEFT JOIN ip_backfill_marks m ON m.tenant_id = a.tenant_id AND m.asset_id = a.asset_id AND m.backfill_version = $3
		WHERE a.tenant_id = $1 AND a.legal_entity_id = $2`, middleware.GetTenantID(ctx), legalEntityID, domain.IPBackfillVersion).
		Scan(&st.Total, &st.Backfilled, &st.OwnershipUnverified, &st.ClassesUnverified); err != nil {
		return nil, err
	}
	st.Pending = st.Total - st.Backfilled
	return &st, nil
}
