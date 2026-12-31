package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// IPModelStore is the persistence for the LEG-11 model additions: priority, ownership history, classes, territories
// and encumbrances. It is separate from IPStore so the IP handlers and their doubles are untouched. Every change
// locks the asset row first, so concurrent changes to one asset are serialised and the checks below are exact.
type IPModelStore interface {
	RecordIPPriority(ctx context.Context, assetID string, r domain.RecordIPPriorityRequest, today string, au Audit) (*domain.IPAsset, error)

	RecordIPOwnership(ctx context.Context, assetID string, r domain.RecordIPOwnershipRequest, today string, au Audit) (*domain.IPOwnership, error)
	ListIPOwnership(ctx context.Context, assetID string) ([]domain.IPOwnership, error)

	AddIPClass(ctx context.Context, assetID string, r domain.AddIPClassRequest, today string, au Audit) (*domain.IPClass, error)
	WithdrawIPClass(ctx context.Context, assetID, classID string, r domain.WithdrawIPClassRequest, today string, au Audit) (*domain.IPClass, error)
	ListIPClasses(ctx context.Context, assetID string) ([]domain.IPClass, error)

	AddIPTerritory(ctx context.Context, assetID string, r domain.AddIPTerritoryRequest, today string, au Audit) (*domain.IPTerritory, error)
	RecordIPTerritoryStatus(ctx context.Context, assetID, territoryID string, r domain.RecordIPTerritoryStatusRequest, today string, au Audit) (*domain.IPTerritory, error)
	ListIPTerritories(ctx context.Context, assetID string) ([]domain.IPTerritory, error)

	AddIPEncumbrance(ctx context.Context, assetID string, r domain.AddIPEncumbranceRequest, today string, au Audit) (*domain.IPEncumbrance, error)
	ReleaseIPEncumbrance(ctx context.Context, assetID, encumbranceID string, r domain.ReleaseIPEncumbranceRequest, today string, au Audit) (*domain.IPEncumbrance, error)
	ListIPEncumbrances(ctx context.Context, assetID string) ([]domain.IPEncumbrance, error)
	// ListRegisterEncumbrances lists the entity's encumbrances on its assets, newest grant first. status is "", ACTIVE or RELEASED.
	ListRegisterEncumbrances(ctx context.Context, legalEntityID, status string) ([]domain.IPEncumbrance, error)
}

var _ IPModelStore = (*PgStore)(nil)

// withLockedIPAsset runs fn in a tenant transaction holding the asset row's lock, and commits if fn succeeds.
func (s *PgStore) withLockedIPAsset(ctx context.Context, assetID, today string, fn func(tx pgx.Tx, a *domain.IPAsset) error) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, assetID, today)
	if err != nil {
		return err
	}
	if err := fn(tx, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- priority ----

func (s *PgStore) RecordIPPriority(ctx context.Context, assetID string, r domain.RecordIPPriorityRequest, today string, au Audit) (*domain.IPAsset, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPAsset
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		if !domain.PriorityApplies(a.IPType) {
			return domain.ErrIPPriorityNotApplicable
		}
		if a.PriorityDate != "" {
			return domain.ErrIPPriorityAlreadySet
		}
		if a.FiledOn != "" && r.PriorityDate > a.FiledOn {
			return domain.InvalidIPFact("priority_date must be on or before the date the asset was filed (" + a.FiledOn + ")")
		}
		if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Office document for the priority claim", au); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ip_assets SET priority_date = $3::date, priority_country = $4, priority_application_no = $5,
			priority_country_check = $6, updated_at = now()
			WHERE asset_id = $1 AND tenant_id = $2`, assetID, a.TenantID, r.PriorityDate, r.PriorityCountry, r.PriorityApplicationNo, checkOrNotChecked(r.CountryCheck)); err != nil {
			return err
		}
		got, err := reloadIPAsset(ctx, tx, a, today)
		if err != nil {
			return err
		}
		out = got
		return ipEmit(ctx, tx, got, "ip.priority_recorded", au, map[string]interface{}{"priority_date": r.PriorityDate,
			"priority_country": r.PriorityCountry, "priority_application_no": r.PriorityApplicationNo, "evidence_ref": r.EvidenceRef,
			"priority_period_check": domain.PriorityPeriodNotChecked, "priority_country_check": checkOrNotChecked(r.CountryCheck)})
	})
	return out, err
}

// ---- ownership ----

const ownershipColumns = `ownership_id, asset_id, owner_name, COALESCE(owner_legal_entity_id,''), basis, TO_CHAR(effective_from,'YYYY-MM-DD'),
	COALESCE(contract_id,''), evidence_ref, office_record_check, recorded_by, recorded_at`

func scanOwnership(r pgx.Row) (*domain.IPOwnership, error) {
	var o domain.IPOwnership
	if err := r.Scan(&o.OwnershipID, &o.AssetID, &o.OwnerName, &o.OwnerLegalEntityID, &o.Basis, &o.EffectiveFrom, &o.ContractID,
		&o.EvidenceRef, &o.OfficeRecordCheck, &o.RecordedBy, &o.RecordedAt); err != nil {
		return nil, err
	}
	return &o, nil
}

func listOwnership(ctx context.Context, tx pgx.Tx, assetID, tenantID string) ([]domain.IPOwnership, error) {
	rows, err := tx.Query(ctx, `SELECT `+ownershipColumns+` FROM ip_ownership WHERE asset_id = $1 AND tenant_id = $2 ORDER BY effective_from, ownership_id`, assetID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPOwnership{}
	for rows.Next() {
		o, err := scanOwnership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return domain.WithOwnershipEnds(out), rows.Err()
}

// insertOwnership appends an ownership entry under the asset lock. addEvidence also links the evidence reference to the
// asset's evidence list (an assignment's evidence is its executed contract, which is already on record).
func insertOwnership(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, r domain.RecordIPOwnershipRequest, addEvidence bool, au Audit) (*domain.IPOwnership, error) {
	var latestOwner, latestFrom string
	err := tx.QueryRow(ctx, `SELECT owner_name, TO_CHAR(effective_from,'YYYY-MM-DD') FROM ip_ownership
		WHERE asset_id = $1 AND tenant_id = $2 ORDER BY effective_from DESC LIMIT 1`, a.AssetID, a.TenantID).Scan(&latestOwner, &latestFrom)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		if r.Basis == "ORIGINAL" {
			return nil, domain.ErrIPOriginalOwnerFirst
		}
		if r.EffectiveFrom <= latestFrom {
			return nil, domain.ErrIPOwnershipOutOfOrder
		}
		if strings.EqualFold(strings.TrimSpace(latestOwner), r.OwnerName) {
			return nil, domain.ErrIPOwnerUnchanged
		}
	}
	if r.ContractID != "" {
		if err := requireExecutedContract(ctx, tx, a, r.ContractID); err != nil {
			return nil, err
		}
	}
	if addEvidence {
		if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Evidence recorded with the ownership change", au); err != nil {
			return nil, err
		}
	}
	id := "ipo-" + uuid.NewString()
	o, err := scanOwnership(tx.QueryRow(ctx, `INSERT INTO ip_ownership (ownership_id, tenant_id, asset_id, owner_name, owner_legal_entity_id, basis, effective_from,
		contract_id, evidence_ref, recorded_by) VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7::date,NULLIF($8,''),$9,$10)
		RETURNING `+ownershipColumns, id, a.TenantID, a.AssetID, r.OwnerName, r.OwnerLegalEntityID, r.Basis, r.EffectiveFrom, r.ContractID, r.EvidenceRef, au.ActorID))
	if err != nil {
		return nil, err
	}
	o.Current = true
	return o, nil
}

func (s *PgStore) RecordIPOwnership(ctx context.Context, assetID string, r domain.RecordIPOwnershipRequest, today string, au Audit) (*domain.IPOwnership, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPOwnership
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		// An assigned-out asset's ownership was settled by the assignment itself and is final with it.
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		o, err := insertOwnership(ctx, tx, a, r, true, au)
		if err != nil {
			return err
		}
		out = o
		return ipEmit(ctx, tx, a, "ip.owner_changed", au, map[string]interface{}{"ownership_id": o.OwnershipID, "owner_name": o.OwnerName,
			"owner_legal_entity_id": o.OwnerLegalEntityID, "basis": o.Basis, "effective_from": o.EffectiveFrom, "contract_id": o.ContractID,
			"evidence_ref": o.EvidenceRef, "office_record_check": o.OfficeRecordCheck})
	})
	return out, err
}

// appendAssignmentOwnership records an assignment as an ownership change, inside the assignment's own transaction.
// The executed contract has already been checked and is the evidence, so no separate evidence row is added.
func appendAssignmentOwnership(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, r domain.AssignIPAssetRequest, au Audit) error {
	ref := strings.TrimSpace(r.AssignmentRef)
	if ref == "" {
		ref = "contract:" + r.ContractID
	}
	_, err := insertOwnership(ctx, tx, a, domain.RecordIPOwnershipRequest{OwnerName: r.Assignee, Basis: "ASSIGNMENT",
		EffectiveFrom: r.AssignedOn, ContractID: r.ContractID, EvidenceRef: ref}, false, au)
	return err
}

func (s *PgStore) ListIPOwnership(ctx context.Context, assetID string) ([]domain.IPOwnership, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listOwnership(ctx, tx, assetID, middleware.GetTenantID(ctx))
}

// ---- classes ----

const classColumns = `class_id, asset_id, scheme, class_code, description, status, COALESCE(TO_CHAR(withdrawn_on,'YYYY-MM-DD'),''),
	COALESCE(withdrawn_by,''), COALESCE(withdraw_reason,''), created_by, created_at`

func scanClass(r pgx.Row) (*domain.IPClass, error) {
	var c domain.IPClass
	if err := r.Scan(&c.ClassID, &c.AssetID, &c.Scheme, &c.ClassCode, &c.Description, &c.Status, &c.WithdrawnOn, &c.WithdrawnBy,
		&c.WithdrawReason, &c.CreatedBy, &c.CreatedAt); err != nil {
		return nil, err
	}
	c.SchemeCheck = domain.NotChecked
	return &c, nil
}

func (s *PgStore) AddIPClass(ctx context.Context, assetID string, r domain.AddIPClassRequest, today string, au Audit) (*domain.IPClass, error) {
	var out *domain.IPClass
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		if err := r.Validate(a.IPType); err != nil {
			return domain.InvalidIPFact(err.Error())
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ip_asset_classes WHERE asset_id = $1 AND tenant_id = $2 AND scheme = $3 AND class_code = $4 AND status = 'ACTIVE'`,
			assetID, a.TenantID, r.Scheme, r.ClassCode).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return domain.ErrIPClassDuplicate
		}
		c, err := scanClass(tx.QueryRow(ctx, `INSERT INTO ip_asset_classes (class_id, tenant_id, asset_id, scheme, class_code, description, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING `+classColumns, "ipc-"+uuid.NewString(), a.TenantID, assetID, r.Scheme, r.ClassCode, r.Description, au.ActorID))
		if err != nil {
			return err
		}
		out = c
		return ipEmit(ctx, tx, a, "ip.class_added", au, map[string]interface{}{"class_id": c.ClassID, "scheme": c.Scheme, "class_code": c.ClassCode})
	})
	return out, err
}

func (s *PgStore) WithdrawIPClass(ctx context.Context, assetID, classID string, r domain.WithdrawIPClassRequest, today string, au Audit) (*domain.IPClass, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPClass
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		cur, err := scanClass(tx.QueryRow(ctx, `SELECT `+classColumns+` FROM ip_asset_classes WHERE class_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`,
			classID, assetID, a.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrIPClassNotFound
		}
		if err != nil {
			return err
		}
		if cur.Status != "ACTIVE" {
			return domain.ErrIPClassWithdrawn
		}
		c, err := scanClass(tx.QueryRow(ctx, `UPDATE ip_asset_classes SET status = 'WITHDRAWN', withdrawn_on = $4::date, withdrawn_by = $5, withdraw_reason = $6
			WHERE class_id = $1 AND asset_id = $2 AND tenant_id = $3 RETURNING `+classColumns, classID, assetID, a.TenantID, r.WithdrawnOn, au.ActorID, r.Reason))
		if err != nil {
			return err
		}
		out = c
		return ipEmit(ctx, tx, a, "ip.class_withdrawn", au, map[string]interface{}{"class_id": classID, "scheme": c.Scheme, "class_code": c.ClassCode,
			"withdrawn_on": r.WithdrawnOn, "reason": r.Reason})
	})
	return out, err
}

func (s *PgStore) ListIPClasses(ctx context.Context, assetID string) ([]domain.IPClass, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+classColumns+` FROM ip_asset_classes WHERE asset_id = $1 AND tenant_id = $2 ORDER BY scheme, class_code, created_at`,
		assetID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPClass{}
	for rows.Next() {
		c, err := scanClass(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ---- territories ----

const territoryColumns = `territory_id, asset_id, territory, status, COALESCE(TO_CHAR(status_on,'YYYY-MM-DD'),''), COALESCE(reference_no,''), code_check,
	created_by, created_at, COALESCE(updated_by,''), updated_at, origin`

func scanTerritory(r pgx.Row) (*domain.IPTerritory, error) {
	var t domain.IPTerritory
	if err := r.Scan(&t.TerritoryID, &t.AssetID, &t.Territory, &t.Status, &t.StatusOn, &t.ReferenceNo, &t.CodeCheck,
		&t.CreatedBy, &t.CreatedAt, &t.UpdatedBy, &t.UpdatedAt, &t.Origin); err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *PgStore) AddIPTerritory(ctx context.Context, assetID string, r domain.AddIPTerritoryRequest, today string, au Audit) (*domain.IPTerritory, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPTerritory
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ip_asset_territories WHERE asset_id = $1 AND tenant_id = $2 AND territory = $3`,
			assetID, a.TenantID, r.Territory).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return domain.ErrIPTerritoryDuplicate
		}
		if r.EvidenceRef != "" {
			if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Office document for territory "+r.Territory+" ("+r.Status+")", au); err != nil {
				return err
			}
		}
		t, err := scanTerritory(tx.QueryRow(ctx, `INSERT INTO ip_asset_territories (territory_id, tenant_id, asset_id, territory, status, status_on, reference_no, created_by, code_check)
			VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::date,NULLIF($7,''),$8,$9) RETURNING `+territoryColumns,
			"ipt-"+uuid.NewString(), a.TenantID, assetID, r.Territory, r.Status, r.StatusOn, r.ReferenceNo, au.ActorID, checkOrNotChecked(r.CodeCheck)))
		if err != nil {
			return err
		}
		out = t
		return ipEmit(ctx, tx, a, "ip.territory_added", au, map[string]interface{}{"territory_id": t.TerritoryID, "territory": t.Territory,
			"status": t.Status, "reference_no": t.ReferenceNo, "evidence_ref": r.EvidenceRef, "code_check": t.CodeCheck})
	})
	return out, err
}

func (s *PgStore) RecordIPTerritoryStatus(ctx context.Context, assetID, territoryID string, r domain.RecordIPTerritoryStatusRequest, today string, au Audit) (*domain.IPTerritory, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPTerritory
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		cur, err := scanTerritory(tx.QueryRow(ctx, `SELECT `+territoryColumns+` FROM ip_asset_territories WHERE territory_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`,
			territoryID, assetID, a.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrIPTerritoryNotFound
		}
		if err != nil {
			return err
		}
		if cur.Status == "REFUSED" || cur.Status == "LAPSED" {
			return domain.ErrIPTerritoryFinal
		}
		if !domain.CanMoveTerritory(cur.Status, r.Status) {
			return domain.ErrIPTerritoryTransition
		}
		// A status keeps the reference it already had unless the office gave a new one (an application number becomes a
		// registration number on grant).
		ref := r.ReferenceNo
		if ref == "" {
			ref = cur.ReferenceNo
		}
		if r.Status == "FILED" || r.Status == "GRANTED" {
			if ref == "" {
				return domain.InvalidIPFact("reference_no is required for a " + r.Status + " territory")
			}
		}
		if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Office document for territory "+cur.Territory+" ("+r.Status+")", au); err != nil {
			return err
		}
		t, err := scanTerritory(tx.QueryRow(ctx, `UPDATE ip_asset_territories SET status = $4, status_on = $5::date, reference_no = NULLIF($6,''), updated_by = $7, updated_at = now()
			WHERE territory_id = $1 AND asset_id = $2 AND tenant_id = $3 RETURNING `+territoryColumns, territoryID, assetID, a.TenantID, r.Status, r.StatusOn, ref, au.ActorID))
		if err != nil {
			return err
		}
		out = t
		return ipEmit(ctx, tx, a, "ip.territory_status_recorded", au, map[string]interface{}{"territory_id": territoryID, "territory": t.Territory,
			"from": cur.Status, "to": t.Status, "status_on": t.StatusOn, "reference_no": t.ReferenceNo, "evidence_ref": r.EvidenceRef})
	})
	return out, err
}

func (s *PgStore) ListIPTerritories(ctx context.Context, assetID string) ([]domain.IPTerritory, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+territoryColumns+` FROM ip_asset_territories WHERE asset_id = $1 AND tenant_id = $2 ORDER BY territory`,
		assetID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPTerritory{}
	for rows.Next() {
		t, err := scanTerritory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ---- encumbrances ----

const encumbranceColumns = `encumbrance_id, asset_id, kind, holder_name, description, TO_CHAR(granted_on,'YYYY-MM-DD'), COALESCE(contract_id,''), evidence_ref,
	office_register_check, status, COALESCE(TO_CHAR(released_on,'YYYY-MM-DD'),''), COALESCE(released_by,''), COALESCE(release_reason,''),
	COALESCE(release_evidence_ref,''), created_by, created_at`

func scanEncumbrance(r pgx.Row) (*domain.IPEncumbrance, error) {
	var e domain.IPEncumbrance
	if err := r.Scan(&e.EncumbranceID, &e.AssetID, &e.Kind, &e.HolderName, &e.Description, &e.GrantedOn, &e.ContractID, &e.EvidenceRef,
		&e.OfficeRegisterCheck, &e.Status, &e.ReleasedOn, &e.ReleasedBy, &e.ReleaseReason, &e.ReleaseEvidenceRef, &e.CreatedBy, &e.CreatedAt); err != nil {
		return nil, err
	}
	return &e, nil
}

// requireNoActiveEncumbrance refuses a disposal of the asset while an encumbrance is still active.
func requireNoActiveEncumbrance(ctx context.Context, tx pgx.Tx, a *domain.IPAsset) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM ip_encumbrances WHERE asset_id = $1 AND tenant_id = $2 AND status = 'ACTIVE'`, a.AssetID, a.TenantID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return domain.ErrIPEncumbered
	}
	return nil
}

func (s *PgStore) AddIPEncumbrance(ctx context.Context, assetID string, r domain.AddIPEncumbranceRequest, today string, au Audit) (*domain.IPEncumbrance, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPEncumbrance
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		if a.Status.Final() {
			return domain.ErrIPAssetWrongStatus
		}
		if r.ContractID != "" {
			if err := requireExecutedContract(ctx, tx, a, r.ContractID); err != nil {
				return err
			}
		}
		if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Evidence recorded with the "+strings.ToLower(strings.ReplaceAll(r.Kind, "_", " ")), au); err != nil {
			return err
		}
		e, err := scanEncumbrance(tx.QueryRow(ctx, `INSERT INTO ip_encumbrances (encumbrance_id, tenant_id, asset_id, kind, holder_name, description, granted_on, contract_id, evidence_ref, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7::date,NULLIF($8,''),$9,$10) RETURNING `+encumbranceColumns,
			"ipx-"+uuid.NewString(), a.TenantID, assetID, r.Kind, r.HolderName, r.Description, r.GrantedOn, r.ContractID, r.EvidenceRef, au.ActorID))
		if err != nil {
			return err
		}
		out = e
		return ipEmit(ctx, tx, a, "ip.encumbrance_added", au, map[string]interface{}{"encumbrance_id": e.EncumbranceID, "kind": e.Kind,
			"holder_name": e.HolderName, "granted_on": e.GrantedOn, "contract_id": e.ContractID, "evidence_ref": e.EvidenceRef,
			"office_register_check": e.OfficeRegisterCheck})
	})
	return out, err
}

// ReleaseIPEncumbrance is allowed on an asset that has since become final: a release only ever reduces a claim on it.
func (s *PgStore) ReleaseIPEncumbrance(ctx context.Context, assetID, encumbranceID string, r domain.ReleaseIPEncumbranceRequest, today string, au Audit) (*domain.IPEncumbrance, error) {
	if err := r.Validate(today); err != nil {
		return nil, asFactErr(err)
	}
	var out *domain.IPEncumbrance
	err := s.withLockedIPAsset(ctx, assetID, today, func(tx pgx.Tx, a *domain.IPAsset) error {
		cur, err := scanEncumbrance(tx.QueryRow(ctx, `SELECT `+encumbranceColumns+` FROM ip_encumbrances WHERE encumbrance_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`,
			encumbranceID, assetID, a.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrIPEncumbranceNotFound
		}
		if err != nil {
			return err
		}
		if cur.Status != "ACTIVE" {
			return domain.ErrIPEncumbranceReleased
		}
		if r.ReleasedOn < cur.GrantedOn {
			return domain.InvalidIPFact("released_on cannot be before the encumbrance was granted (" + cur.GrantedOn + ")")
		}
		if err := insertSourceEvidence(ctx, tx, a, r.EvidenceRef, "Evidence recorded with the release of an encumbrance", au); err != nil {
			return err
		}
		e, err := scanEncumbrance(tx.QueryRow(ctx, `UPDATE ip_encumbrances SET status = 'RELEASED', released_on = $4::date, released_by = $5, release_reason = $6, release_evidence_ref = $7
			WHERE encumbrance_id = $1 AND asset_id = $2 AND tenant_id = $3 RETURNING `+encumbranceColumns,
			encumbranceID, assetID, a.TenantID, r.ReleasedOn, au.ActorID, r.Reason, r.EvidenceRef))
		if err != nil {
			return err
		}
		out = e
		return ipEmit(ctx, tx, a, "ip.encumbrance_released", au, map[string]interface{}{"encumbrance_id": encumbranceID, "kind": e.Kind,
			"holder_name": e.HolderName, "released_on": r.ReleasedOn, "reason": r.Reason, "evidence_ref": r.EvidenceRef})
	})
	return out, err
}

func (s *PgStore) ListIPEncumbrances(ctx context.Context, assetID string) ([]domain.IPEncumbrance, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+encumbranceColumns+` FROM ip_encumbrances WHERE asset_id = $1 AND tenant_id = $2 ORDER BY granted_on DESC, encumbrance_id`,
		assetID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPEncumbrance{}
	for rows.Next() {
		e, err := scanEncumbrance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRegisterEncumbrances(ctx context.Context, legalEntityID, status string) ([]domain.IPEncumbrance, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT e.encumbrance_id, e.asset_id, e.kind, e.holder_name, e.description, TO_CHAR(e.granted_on,'YYYY-MM-DD'), COALESCE(e.contract_id,''), e.evidence_ref,
		e.office_register_check, e.status, COALESCE(TO_CHAR(e.released_on,'YYYY-MM-DD'),''), COALESCE(e.released_by,''), COALESCE(e.release_reason,''),
		COALESCE(e.release_evidence_ref,''), e.created_by, e.created_at, a.title
		FROM ip_encumbrances e JOIN ip_assets a ON a.asset_id = e.asset_id AND a.tenant_id = e.tenant_id
		WHERE e.tenant_id = $1 AND a.legal_entity_id = $2 AND ($3 = '' OR e.status = $3)
		ORDER BY e.granted_on DESC, e.encumbrance_id`, middleware.GetTenantID(ctx), legalEntityID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPEncumbrance{}
	for rows.Next() {
		var e domain.IPEncumbrance
		if err := rows.Scan(&e.EncumbranceID, &e.AssetID, &e.Kind, &e.HolderName, &e.Description, &e.GrantedOn, &e.ContractID, &e.EvidenceRef,
			&e.OfficeRegisterCheck, &e.Status, &e.ReleasedOn, &e.ReleasedBy, &e.ReleaseReason, &e.ReleaseEvidenceRef, &e.CreatedBy, &e.CreatedAt, &e.AssetTitle); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// asFactErr keeps the evidence rule's own error and makes any other validation failure a caller error (400).
func asFactErr(err error) error {
	if errors.Is(err, domain.ErrIPFactEvidenceRequired) {
		return err
	}
	return domain.InvalidIPFact(err.Error())
}

// checkOrNotChecked is the stored jurisdiction check: what the handler recorded, else NOT_CHECKED.
func checkOrNotChecked(c string) string {
	if c == "" {
		return domain.NotChecked
	}
	return c
}
