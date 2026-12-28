package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// AuthorityStore is Round 2 directive Q7: versioned signing authority profiles. Optional interface, like ExecutionStore.
type AuthorityStore interface {
	CreateSigningAuthorityProfile(ctx context.Context, p *domain.SigningAuthorityProfile, a Audit) error
	GetSigningAuthorityProfile(ctx context.Context, id string) (*domain.SigningAuthorityProfile, error)
	ListSigningAuthorityProfiles(ctx context.Context, f AuthorityProfileFilter) ([]domain.SigningAuthorityProfile, error)
	ApproveSigningAuthorityProfile(ctx context.Context, id, note string, a Audit) (*domain.SigningAuthorityProfile, error)
	RetireSigningAuthorityProfile(ctx context.Context, id, reason string, a Audit) (*domain.SigningAuthorityProfile, error)
	// ApprovedAuthorityProfilesFor returns the APPROVED profiles of one legal entity and contract type.
	ApprovedAuthorityProfilesFor(ctx context.Context, legalEntityID string, ct domain.ContractType) ([]domain.SigningAuthorityProfile, error)
}

var _ AuthorityStore = (*PgStore)(nil)

type AuthorityProfileFilter struct {
	Status, ContractType, LegalEntityID, ProfileKey string
}

const authProfileColumns = `profile_id, tenant_id, profile_key, profile_version, contract_type, legal_entity_id, currency, minor_unit_exponent,
	allowed_capacities, single_signer_limit_minor, joint_signer_limit_minor, joint_min_signatories, board_resolution_above_minor,
	legal_source_ref, TO_CHAR(effective_from,'YYYY-MM-DD'), TO_CHAR(effective_to,'YYYY-MM-DD'), status, authored_by, authored_at,
	approved_by, approved_at, approval_note, retired_by, retired_at, retirement_reason, row_version`

func scanAuthProfile(row pgx.Row) (*domain.SigningAuthorityProfile, error) {
	var p domain.SigningAuthorityProfile
	var ct, status string
	if err := row.Scan(&p.ProfileID, &p.TenantID, &p.ProfileKey, &p.ProfileVersion, &ct, &p.LegalEntityID, &p.Currency, &p.MinorExponent,
		&p.AllowedCapacities, &p.SingleSignerLimitMinor, &p.JointSignerLimitMinor, &p.JointMinSignatories, &p.BoardResolutionAboveMinor,
		&p.LegalSourceRef, &p.EffectiveFrom, &p.EffectiveTo, &status, &p.AuthoredBy, &p.AuthoredAt,
		&p.ApprovedBy, &p.ApprovedAt, &p.ApprovalNote, &p.RetiredBy, &p.RetiredAt, &p.RetirementReason, &p.RowVersion); err != nil {
		return nil, err
	}
	p.ContractType, p.Status = domain.ContractType(ct), domain.AuthorityProfileStatus(status)
	return &p, nil
}

func (s *PgStore) emitAuthProfile(ctx context.Context, tx pgx.Tx, eventType string, p *domain.SigningAuthorityProfile, a Audit) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "signing_authority_profiles", "profile_id", p.ProfileID, p.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "contract_signing_authority_profile", AggregateID: p.ProfileID, EventType: eventType,
		TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, TenantID: p.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: p,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func (s *PgStore) CreateSigningAuthorityProfile(ctx context.Context, p *domain.SigningAuthorityProfile, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	var lastVersion int
	var ct, entity, cur string
	err = tx.QueryRow(ctx, `SELECT profile_version, contract_type, legal_entity_id, currency FROM signing_authority_profiles
		WHERE tenant_id=$1 AND profile_key=$2 ORDER BY profile_version DESC LIMIT 1 FOR UPDATE`, tenant, p.ProfileKey).Scan(&lastVersion, &ct, &entity, &cur)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		if ct != string(p.ContractType) || entity != p.LegalEntityID || cur != p.Currency {
			return policyErr(409, domain.CodeAuthorityProfileInvalid, "profile_key already names a profile for a different contract type, legal entity or currency; use a new profile_key")
		}
	}
	p.TenantID, p.ProfileID, p.ProfileVersion = tenant, "sap-"+uuid.NewString(), lastVersion+1
	p.Status, p.AuthoredBy, p.AuthoredAt, p.RowVersion = domain.AuthorityProfileDraft, a.ActorID, time.Now().UTC(), 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO signing_authority_profiles (profile_id, tenant_id, profile_key, profile_version, contract_type, legal_entity_id, currency,
			minor_unit_exponent, allowed_capacities, single_signer_limit_minor, joint_signer_limit_minor, joint_min_signatories,
			board_resolution_above_minor, legal_source_ref, effective_from, effective_to, status, authored_by, authored_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,'DRAFT',$17,$18)`,
		p.ProfileID, p.TenantID, p.ProfileKey, p.ProfileVersion, string(p.ContractType), p.LegalEntityID, p.Currency,
		p.MinorExponent, p.AllowedCapacities, p.SingleSignerLimitMinor, p.JointSignerLimitMinor, p.JointMinSignatories,
		p.BoardResolutionAboveMinor, p.LegalSourceRef, p.EffectiveFrom, p.EffectiveTo, p.AuthoredBy, p.AuthoredAt); err != nil {
		return fmt.Errorf("insert signing authority profile: %w", err)
	}
	if err := s.emitAuthProfile(ctx, tx, "contract.signing_authority_profile.drafted", p, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetSigningAuthorityProfile(ctx context.Context, id string) (*domain.SigningAuthorityProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanAuthProfile(tx.QueryRow(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles WHERE profile_id=$1 AND tenant_id=$2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAuthorityProfileNotFound
	}
	return p, err
}

func (s *PgStore) ListSigningAuthorityProfiles(ctx context.Context, f AuthorityProfileFilter) ([]domain.SigningAuthorityProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles
		WHERE tenant_id=$1 AND ($2='' OR status=$2) AND ($3='' OR contract_type=$3) AND ($4='' OR legal_entity_id=$4) AND ($5='' OR profile_key=$5)
		ORDER BY profile_key, profile_version`, middleware.GetTenantID(ctx), f.Status, f.ContractType, f.LegalEntityID, f.ProfileKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SigningAuthorityProfile{}
	for rows.Next() {
		p, err := scanAuthProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func lockAuthProfileTx(ctx context.Context, tx pgx.Tx, id string) (*domain.SigningAuthorityProfile, error) {
	p, err := scanAuthProfile(tx.QueryRow(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles WHERE profile_id=$1 AND tenant_id=$2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAuthorityProfileNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) ApproveSigningAuthorityProfile(ctx context.Context, id, note string, a Audit) (*domain.SigningAuthorityProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockAuthProfileTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status != domain.AuthorityProfileDraft {
		return nil, policyErr(409, domain.CodeAuthorityNotDecidable, "only a DRAFT signing authority profile can be approved")
	}
	if domain.SameSubject(a.ActorID, p.AuthoredBy) {
		return nil, policyErr(403, domain.CodeAuthoritySelfApproval, "the author of a signing authority profile may not approve it")
	}
	var supersededID string
	err = tx.QueryRow(ctx, `SELECT profile_id FROM signing_authority_profiles WHERE tenant_id=$1 AND legal_entity_id=$2 AND contract_type=$3
		AND currency=$4 AND status='APPROVED' FOR UPDATE`, p.TenantID, p.LegalEntityID, string(p.ContractType), p.Currency).Scan(&supersededID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var old *domain.SigningAuthorityProfile
	if supersededID != "" {
		if _, err := tx.Exec(ctx, `UPDATE signing_authority_profiles SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
			WHERE profile_id=$3 AND tenant_id=$4`, a.ActorID, "superseded by "+p.ProfileID, supersededID, p.TenantID); err != nil {
			return nil, err
		}
		if old, err = scanAuthProfile(tx.QueryRow(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles WHERE profile_id=$1 AND tenant_id=$2`, supersededID, p.TenantID)); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE signing_authority_profiles SET status='APPROVED', approved_by=$1, approved_at=now(), approval_note=NULLIF($2,''), updated_at=now()
		WHERE profile_id=$3 AND tenant_id=$4`, a.ActorID, strings.TrimSpace(note), id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanAuthProfile(tx.QueryRow(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles WHERE profile_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if old != nil {
		if err := s.emitAuthProfile(ctx, tx, "contract.signing_authority_profile.retired", old, a); err != nil {
			return nil, err
		}
	}
	if err := s.emitAuthProfile(ctx, tx, "contract.signing_authority_profile.approved", out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) RetireSigningAuthorityProfile(ctx context.Context, id, reason string, a Audit) (*domain.SigningAuthorityProfile, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, policyErr(422, domain.CodeAuthorityProfileInvalid, "reason is required to retire a signing authority profile")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockAuthProfileTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if p.Status == domain.AuthorityProfileRetired {
		return nil, policyErr(409, domain.CodeAuthorityNotDecidable, "signing authority profile is already RETIRED")
	}
	if _, err := tx.Exec(ctx, `UPDATE signing_authority_profiles SET status='RETIRED', retired_by=$1, retired_at=now(), retirement_reason=$2, updated_at=now()
		WHERE profile_id=$3 AND tenant_id=$4`, a.ActorID, reason, id, p.TenantID); err != nil {
		return nil, err
	}
	out, err := scanAuthProfile(tx.QueryRow(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles WHERE profile_id=$1 AND tenant_id=$2`, id, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emitAuthProfile(ctx, tx, "contract.signing_authority_profile.retired", out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) ApprovedAuthorityProfilesFor(ctx context.Context, legalEntityID string, ct domain.ContractType) ([]domain.SigningAuthorityProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+authProfileColumns+` FROM signing_authority_profiles
		WHERE tenant_id=$1 AND legal_entity_id=$2 AND contract_type=$3 AND status='APPROVED' ORDER BY currency`,
		middleware.GetTenantID(ctx), legalEntityID, string(ct))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SigningAuthorityProfile
	for rows.Next() {
		p, err := scanAuthProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}
