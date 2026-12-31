package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// JurisdictionProfileStore reads a contract's jurisdiction profile. It is a separate, optional interface (like
// LifecycleExtStore) so existing handler doubles are untouched.
type JurisdictionProfileStore interface {
	// LoadJurisdictionProfile returns the profile, or the LEGACY profile (NOT_CHECKED, never certified) when the
	// contract has no profile row.
	LoadJurisdictionProfile(ctx context.Context, contractID string) (*domain.JurisdictionProfile, error)
	// JurisdictionPolicyRequired reports whether a tenant review policy requires a JURISDICTION review for the contract.
	JurisdictionPolicyRequired(ctx context.Context, contractID string) (bool, error)
}

const profileColumns = `gate_mode, provenance, COALESCE(import_source_reference,''), COALESCE(import_source_sha256,''), COALESCE(forum_jurisdiction,''),
	COALESCE(incorporation_jurisdiction,''), COALESCE(performance_location,''), regulatory_regimes,
	COALESCE(unresolved_jurisdiction_ref,''), jurisdiction_review, certified_by, certified_at, scan_status`

func scanProfile(row pgx.Row) (*domain.JurisdictionProfile, error) {
	var p domain.JurisdictionProfile
	if err := row.Scan(&p.JurisdictionGate, &p.Provenance, &p.ImportSourceReference, &p.ImportSourceSHA256, &p.ForumJurisdiction,
		&p.IncorporationJurisdiction, &p.PerformanceLocation, &p.RegulatoryRegimes, &p.UnresolvedJurisdictionRef,
		&p.JurisdictionReview, &p.JurisdictionCertifiedBy, &p.JurisdictionCertifiedAt, &p.ScanStatus); err != nil {
		return nil, err
	}
	if p.ScanStatus == domain.ScanNotApplicable {
		p.ScanStatus = ""
	}
	if len(p.RegulatoryRegimes) == 0 {
		p.RegulatoryRegimes = nil
	}
	return &p, nil
}

// loadProfileTx reads the profile in an open transaction; a contract with no row reads as LEGACY.
func loadProfileTx(ctx context.Context, tx pgx.Tx, tenantID, contractID string) (*domain.JurisdictionProfile, bool, error) {
	p, err := scanProfile(tx.QueryRow(ctx, `SELECT `+profileColumns+` FROM contract_jurisdiction_profiles
		WHERE contract_id=$1 AND tenant_id=$2`, contractID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		l := domain.LegacyJurisdictionProfile()
		return &l, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return p, true, nil
}

func (s *PgStore) LoadJurisdictionProfile(ctx context.Context, contractID string) (*domain.JurisdictionProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, _, err := loadProfileTx(ctx, tx, middleware.GetTenantID(ctx), contractID)
	return p, err
}

func (s *PgStore) JurisdictionPolicyRequired(ctx context.Context, contractID string) (bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContractShared(ctx, tx, contractID)
	if err != nil {
		return false, err
	}
	return jurisdictionPolicyRequiredTx(ctx, tx, c)
}

func jurisdictionPolicyRequiredTx(ctx context.Context, tx pgx.Tx, c *domain.Contract) (bool, error) {
	kinds, err := requiredReviewKinds(ctx, tx, c)
	if err != nil {
		return false, err
	}
	for _, k := range kinds {
		if k == "JURISDICTION" {
			return true, nil
		}
	}
	return false, nil
}

// insertProfileTx records the profile of a new contract (called from CreateContract in its transaction).
func insertProfileTx(ctx context.Context, tx pgx.Tx, c *domain.Contract) error {
	p := c.JurisdictionProfile
	if p.JurisdictionGate == "" {
		return nil
	}
	if p.Provenance == "" {
		p.Provenance = domain.ProvenanceNative
	}
	scan := domain.ScanNotApplicable
	if p.Provenance == domain.ProvenanceImportedUnverified {
		// Never default an import to anything that reads as scanned.
		scan = p.ScanStatus
		if scan == "" {
			scan = domain.ScanNotScanned
		}
	}
	regimes := p.RegulatoryRegimes
	if regimes == nil {
		regimes = []string{}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO contract_jurisdiction_profiles
			(contract_id, tenant_id, gate_mode, provenance, import_source_reference, import_source_sha256, forum_jurisdiction,
			 incorporation_jurisdiction, performance_location, regulatory_regimes, unresolved_jurisdiction_ref, scan_status)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($12,''),NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),$9,NULLIF($10,''),$11)`,
		c.ContractID, c.TenantID, p.JurisdictionGate, p.Provenance, p.ImportSourceReference, p.ForumJurisdiction,
		p.IncorporationJurisdiction, p.PerformanceLocation, regimes, p.UnresolvedJurisdictionRef, scan, p.ImportSourceSHA256)
	return err
}

// updateProfileTx runs inside UpdateContract. The contract's version moves on, so a certification of the previous
// version no longer stands: the review state drops back to NOT_CHECKED. When the handler supplied a profile its
// separate fields are written (creating a LEGACY-gated row for a legacy contract).
func updateProfileTx(ctx context.Context, tx pgx.Tx, c *domain.Contract) error {
	p := c.JurisdictionProfile
	if p.JurisdictionGate != "" {
		regimes := p.RegulatoryRegimes
		if regimes == nil {
			regimes = []string{}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO contract_jurisdiction_profiles
				(contract_id, tenant_id, gate_mode, provenance, forum_jurisdiction, incorporation_jurisdiction,
				 performance_location, regulatory_regimes, unresolved_jurisdiction_ref)
			VALUES ($1,$2,$3,'NATIVE',NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,NULLIF($8,''))
			ON CONFLICT (contract_id, tenant_id) DO UPDATE SET
				forum_jurisdiction=EXCLUDED.forum_jurisdiction,
				incorporation_jurisdiction=EXCLUDED.incorporation_jurisdiction,
				performance_location=EXCLUDED.performance_location,
				regulatory_regimes=EXCLUDED.regulatory_regimes,
				unresolved_jurisdiction_ref=EXCLUDED.unresolved_jurisdiction_ref,
				updated_at=now()`,
			c.ContractID, c.TenantID, p.JurisdictionGate, p.ForumJurisdiction, p.IncorporationJurisdiction,
			p.PerformanceLocation, regimes, p.UnresolvedJurisdictionRef); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE contract_jurisdiction_profiles
		SET jurisdiction_review='NOT_CHECKED', certified_review_id=NULL, certified_by=NULL, certified_at=NULL, updated_at=now()
		WHERE contract_id=$1 AND tenant_id=$2 AND jurisdiction_review='CERTIFIED'`, c.ContractID, c.TenantID)
	return err
}

// certifyProfileTx marks the contract's jurisdiction CERTIFIED because a JURISDICTION review of its current version
// was approved. A legacy contract gets a LEGACY-gated row.
func certifyProfileTx(ctx context.Context, tx pgx.Tx, c *domain.Contract, reviewID, by string, at time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO contract_jurisdiction_profiles (contract_id, tenant_id, gate_mode, jurisdiction_review, certified_review_id, certified_by, certified_at)
		VALUES ($1,$2,'LEGACY','CERTIFIED',$3,$4,$5)
		ON CONFLICT (contract_id, tenant_id) DO UPDATE SET jurisdiction_review='CERTIFIED', certified_review_id=EXCLUDED.certified_review_id,
			certified_by=EXCLUDED.certified_by, certified_at=EXCLUDED.certified_at, updated_at=now()`,
		c.ContractID, c.TenantID, reviewID, by, at)
	return err
}

// jurisdictionGateTx evaluates the gate under the contract row lock for a protected action.
func jurisdictionGateTx(ctx context.Context, tx pgx.Tx, c *domain.Contract, action string) error {
	p, _, err := loadProfileTx(ctx, tx, c.TenantID, c.ContractID)
	if err != nil {
		return err
	}
	required := false
	if action == domain.ActionApprove {
		if required, err = jurisdictionPolicyRequiredTx(ctx, tx, c); err != nil {
			return err
		}
	}
	if b := domain.EvaluateJurisdictionGate(*p, action, required); b != nil {
		return b
	}
	return nil
}
