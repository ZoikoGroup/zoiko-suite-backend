package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// VotingStore is the persistence for Q10 (migration 000009): voting policies, identity bindings, entitlement
// snapshots, proxy delegations, conflicts, ballots, certification, restart and external adoption. PgStore implements it.
type VotingStore interface {
	CreateVotingPolicy(ctx context.Context, actorID string, req domain.CreateVotingPolicyRequest) (*domain.VotingPolicy, error)
	GetVotingPolicy(ctx context.Context, id string) (*domain.VotingPolicy, error)
	ListVotingPolicies(ctx context.Context, f domain.VotingPolicyFilter) ([]domain.VotingPolicy, error)
	ApproveVotingPolicy(ctx context.Context, id, actorID string, req domain.ApproveVotingPolicyRequest) (*domain.VotingPolicy, error)
	RetireVotingPolicy(ctx context.Context, id, actorID string, req domain.RetireVotingPolicyRequest) (*domain.VotingPolicy, error)

	RecordIdentityBinding(ctx context.Context, actorID string, req domain.RecordIdentityBindingRequest) (*domain.IdentityBinding, error)
	GetIdentityBinding(ctx context.Context, id string) (*domain.IdentityBinding, error)
	ListIdentityBindings(ctx context.Context, f domain.IdentityBindingFilter) ([]domain.IdentityBinding, error)
	VerifyIdentityBinding(ctx context.Context, id, actorID string, req domain.VerifyIdentityBindingRequest) (*domain.IdentityBinding, error)
	RevokeIdentityBinding(ctx context.Context, id, actorID string, req domain.RevokeIdentityBindingRequest) (*domain.IdentityBinding, error)

	PolicyVotingStore
}

const policyColumns = `policy_id::text, tenant_id, legal_entity_id, policy_key, version, decision_type, jurisdiction, instrument_ref,
	instrument_version, TO_CHAR(effective_from,'YYYY-MM-DD'), TO_CHAR(effective_to,'YYYY-MM-DD'), rules, content_hash, status,
	authored_by, authored_at, approved_by, approval_evidence_ref, approved_at, retired_by, retired_at, retirement_reason, row_version`

func scanPolicy(row pgx.Row) (*domain.VotingPolicy, error) {
	var p domain.VotingPolicy
	var rules []byte
	if err := row.Scan(&p.PolicyID, &p.TenantID, &p.LegalEntityID, &p.PolicyKey, &p.Version, &p.DecisionType, &p.Jurisdiction,
		&p.InstrumentRef, &p.InstrumentVersion, &p.EffectiveFrom, &p.EffectiveTo, &rules, &p.ContentHash, &p.Status,
		&p.AuthoredBy, &p.AuthoredAt, &p.ApprovedBy, &p.ApprovalEvidenceRef, &p.ApprovedAt, &p.RetiredBy, &p.RetiredAt,
		&p.RetirementReason, &p.RowVersion); err != nil {
		return nil, err
	}
	r, err := domain.DecodeRules(rules)
	if err != nil {
		return nil, err
	}
	p.Rules = *r
	return &p, nil
}

// tenantTx begins a transaction scoped to the caller's tenant.
func (s *PgStore) tenantTx(ctx context.Context) (pgx.Tx, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", err
	}
	return tx, tenantID, nil
}

func parseUUID(id string, notFound error) error {
	if _, err := uuid.Parse(id); err != nil {
		return notFound
	}
	return nil
}

func getPolicyTx(ctx context.Context, tx pgx.Tx, tenantID, id string, forUpdate bool) (*domain.VotingPolicy, error) {
	if err := parseUUID(id, domain.ErrNotFound); err != nil {
		return nil, err
	}
	q := `SELECT ` + policyColumns + ` FROM board_voting_policies WHERE policy_id=$1::uuid AND tenant_id=$2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	p, err := scanPolicy(tx.QueryRow(ctx, q, id, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("voting policy")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	if forUpdate {
		if err := domain.CheckExpectedVersion(ctx, p.RowVersion); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *PgStore) CreateVotingPolicy(ctx context.Context, actorID string, req domain.CreateVotingPolicyRequest) (*domain.VotingPolicy, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var version int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM board_voting_policies
		WHERE tenant_id=$1 AND legal_entity_id=$2 AND policy_key=$3`, tenantID, req.LegalEntityID, req.PolicyKey).Scan(&version); err != nil {
		return nil, mapPgError(err)
	}
	p := &domain.VotingPolicy{
		PolicyID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID, PolicyKey: req.PolicyKey,
		Version: version, DecisionType: req.DecisionType, Jurisdiction: req.Jurisdiction, InstrumentRef: req.InstrumentRef,
		InstrumentVersion: req.InstrumentVersion, EffectiveFrom: req.EffectiveFrom, EffectiveTo: req.EffectiveTo,
		Rules: req.Rules, Status: domain.PolicyStatusDraft, AuthoredBy: actorID, AuthoredAt: time.Now().UTC(), RowVersion: 1,
	}
	p.ContentHash = p.ComputeContentHash()
	rules, err := json.Marshal(p.Rules)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_voting_policies (policy_id, tenant_id, legal_entity_id, policy_key, version, decision_type, jurisdiction,
		  instrument_ref, instrument_version, effective_from, effective_to, rules, content_hash, status, authored_by, authored_at)
		VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10::date,$11::date,$12::jsonb,$13,'DRAFT',$14,$15)`,
		p.PolicyID, tenantID, p.LegalEntityID, p.PolicyKey, p.Version, p.DecisionType, p.Jurisdiction, p.InstrumentRef,
		p.InstrumentVersion, p.EffectiveFrom, p.EffectiveTo, string(rules), p.ContentHash, actorID, p.AuthoredAt); err != nil {
		if isUniqueViolation(err) {
			return nil, domain.ErrInvalidState.WithDetail("a concurrent policy version was created; retry")
		}
		return nil, mapPgError(err)
	}
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	p.TenantID = ""
	return p, nil
}

func (s *PgStore) GetVotingPolicy(ctx context.Context, id string) (*domain.VotingPolicy, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getPolicyTx(ctx, tx, tenantID, id, false)
}

func (s *PgStore) ListVotingPolicies(ctx context.Context, f domain.VotingPolicyFilter) ([]domain.VotingPolicy, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + policyColumns + ` FROM board_voting_policies WHERE tenant_id=$1`
	args := []any{tenantID}
	add := func(col, v string) {
		if v != "" {
			args = append(args, v)
			q += ` AND ` + col + `=$` + itoa(len(args))
		}
	}
	add("legal_entity_id", f.LegalEntityID)
	add("status", f.Status)
	add("decision_type", f.DecisionType)
	add("policy_key", f.PolicyKey)
	args, page := pageClause(args, f.Limit, f.Offset)
	q += ` ORDER BY legal_entity_id, policy_key, version, policy_id` + page
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.VotingPolicy{}
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func itoa(n int) string { return strconv.Itoa(n) }

func (s *PgStore) ApproveVotingPolicy(ctx context.Context, id, actorID string, req domain.ApproveVotingPolicyRequest) (*domain.VotingPolicy, error) {
	if strings.TrimSpace(req.ApprovalEvidenceRef) == "" {
		return nil, domain.ErrInvalidField
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := getPolicyTx(ctx, tx, tenantID, id, true)
	if err != nil {
		return nil, err
	}
	if p.Status != domain.PolicyStatusDraft {
		return nil, domain.ErrInvalidState.WithDetail("only a DRAFT policy can be approved")
	}
	// Maker-checker: the author cannot approve their own policy.
	if p.AuthoredBy == actorID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if err := p.Rules.Validate(); err != nil {
		return nil, err
	}
	if p.ComputeContentHash() != p.ContentHash {
		return nil, domain.ErrVotingPolicyChanged
	}
	now := time.Now().UTC()
	ev := strings.TrimSpace(req.ApprovalEvidenceRef)
	if _, err := tx.Exec(ctx, `UPDATE board_voting_policies SET status='APPROVED', approved_by=$1, approval_evidence_ref=$2, approved_at=$3
		WHERE policy_id=$4::uuid AND tenant_id=$5`, actorID, ev, now, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	p.Status, p.ApprovedBy, p.ApprovalEvidenceRef, p.ApprovedAt = domain.PolicyStatusApproved, &actorID, &ev, &now
	if err := tx.QueryRow(ctx, `SELECT row_version FROM board_voting_policies WHERE policy_id=$1::uuid AND tenant_id=$2`, id, tenantID).Scan(&p.RowVersion); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) RetireVotingPolicy(ctx context.Context, id, actorID string, req domain.RetireVotingPolicyRequest) (*domain.VotingPolicy, error) {
	if strings.TrimSpace(req.Reason) == "" {
		return nil, domain.ErrReasonRequired
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := getPolicyTx(ctx, tx, tenantID, id, true)
	if err != nil {
		return nil, err
	}
	if p.Status != domain.PolicyStatusApproved {
		return nil, domain.ErrInvalidState.WithDetail("only an APPROVED policy can be retired")
	}
	now := time.Now().UTC()
	reason := strings.TrimSpace(req.Reason)
	if _, err := tx.Exec(ctx, `UPDATE board_voting_policies SET status='RETIRED', retired_by=$1, retired_at=$2, retirement_reason=$3
		WHERE policy_id=$4::uuid AND tenant_id=$5`, actorID, now, reason, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	p.Status, p.RetiredBy, p.RetiredAt, p.RetirementReason = domain.PolicyStatusRetired, &actorID, &now, &reason
	if err := tx.QueryRow(ctx, `SELECT row_version FROM board_voting_policies WHERE policy_id=$1::uuid AND tenant_id=$2`, id, tenantID).Scan(&p.RowVersion); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// ---------------------------------------------------------------- identity bindings

const bindingColumns = `binding_id::text, tenant_id, legal_entity_id, party_id, principal_id, binding_kind, authority_evidence_ref,
	valid_from, valid_to, provenance, recorded_by, recorded_at, verification_status, verified_by, verified_at,
	verification_evidence_ref, revoked_by, revoked_at, revocation_effective_at, revocation_reason, row_version`

func scanBinding(row pgx.Row) (*domain.IdentityBinding, error) {
	var b domain.IdentityBinding
	if err := row.Scan(&b.BindingID, &b.TenantID, &b.LegalEntityID, &b.PartyID, &b.PrincipalID, &b.BindingKind,
		&b.AuthorityEvidenceRef, &b.ValidFrom, &b.ValidTo, &b.Provenance, &b.RecordedBy, &b.RecordedAt,
		&b.VerificationStatus, &b.VerifiedBy, &b.VerifiedAt, &b.VerificationEvidenceRef, &b.RevokedBy, &b.RevokedAt,
		&b.RevocationEffectiveAt, &b.RevocationReason, &b.RowVersion); err != nil {
		return nil, err
	}
	b.IAMPrincipalCheck = domain.MarkerNotChecked
	return &b, nil
}

func getBindingTx(ctx context.Context, tx pgx.Tx, tenantID, id string, forUpdate bool) (*domain.IdentityBinding, error) {
	if err := parseUUID(id, domain.ErrNotFound); err != nil {
		return nil, err
	}
	q := `SELECT ` + bindingColumns + ` FROM board_identity_bindings WHERE binding_id=$1::uuid AND tenant_id=$2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	b, err := scanBinding(tx.QueryRow(ctx, q, id, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("identity binding")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	if forUpdate {
		if err := domain.CheckExpectedVersion(ctx, b.RowVersion); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (s *PgStore) RecordIdentityBinding(ctx context.Context, actorID string, req domain.RecordIdentityBindingRequest) (*domain.IdentityBinding, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id := uuid.NewString()
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_identity_bindings (binding_id, tenant_id, legal_entity_id, party_id, principal_id, binding_kind,
		  authority_evidence_ref, valid_from, valid_to, provenance, recorded_by)
		VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, tenantID, req.LegalEntityID, req.PartyID, req.PrincipalID, req.BindingKind, nullableText(strings.TrimSpace(req.AuthorityEvidenceRef)),
		req.ValidFrom.UTC(), nullableTime(req.ValidTo), strings.TrimSpace(req.Provenance), actorID); err != nil {
		return nil, mapPgError(err)
	}
	b, err := getBindingTx(ctx, tx, tenantID, id, false)
	if err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, b); err != nil {
		return nil, err
	}
	b.TenantID = ""
	return b, nil
}

func nullableTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (s *PgStore) GetIdentityBinding(ctx context.Context, id string) (*domain.IdentityBinding, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getBindingTx(ctx, tx, tenantID, id, false)
}

func (s *PgStore) ListIdentityBindings(ctx context.Context, f domain.IdentityBindingFilter) ([]domain.IdentityBinding, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + bindingColumns + ` FROM board_identity_bindings WHERE tenant_id=$1`
	args := []any{tenantID}
	add := func(col, v string) {
		if v != "" {
			args = append(args, v)
			q += ` AND ` + col + `=$` + itoa(len(args))
		}
	}
	add("legal_entity_id", f.LegalEntityID)
	add("party_id", f.PartyID)
	add("principal_id", f.PrincipalID)
	args, page := pageClause(args, f.Limit, f.Offset)
	q += ` ORDER BY recorded_at, binding_id` + page
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.IdentityBinding{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *PgStore) VerifyIdentityBinding(ctx context.Context, id, actorID string, req domain.VerifyIdentityBindingRequest) (*domain.IdentityBinding, error) {
	if strings.TrimSpace(req.VerificationEvidenceRef) == "" {
		return nil, domain.ErrInvalidField
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := getBindingTx(ctx, tx, tenantID, id, true)
	if err != nil {
		return nil, err
	}
	if b.VerificationStatus == domain.BindingVerified || b.RevokedAt != nil {
		return nil, domain.ErrInvalidState.WithDetail("only an unrevoked UNVERIFIED binding can be verified")
	}
	// Independent verification: neither the person who recorded the mapping nor the principal it binds.
	if actorID == b.RecordedBy || actorID == b.PrincipalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	now := time.Now().UTC()
	ev := strings.TrimSpace(req.VerificationEvidenceRef)
	if _, err := tx.Exec(ctx, `UPDATE board_identity_bindings SET verification_status='VERIFIED', verified_by=$1, verified_at=$2,
		verification_evidence_ref=$3 WHERE binding_id=$4::uuid AND tenant_id=$5`, actorID, now, ev, id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	if b, err = getBindingTx(ctx, tx, tenantID, id, false); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, b); err != nil {
		return nil, err
	}
	return b, nil
}

func (s *PgStore) RevokeIdentityBinding(ctx context.Context, id, actorID string, req domain.RevokeIdentityBindingRequest) (*domain.IdentityBinding, error) {
	if strings.TrimSpace(req.Reason) == "" {
		return nil, domain.ErrReasonRequired
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := getBindingTx(ctx, tx, tenantID, id, true)
	if err != nil {
		return nil, err
	}
	if b.RevokedAt != nil {
		return nil, domain.ErrInvalidState.WithDetail("the binding is already revoked")
	}
	now := time.Now().UTC()
	eff := now
	if req.EffectiveAt != nil {
		eff = req.EffectiveAt.UTC()
	}
	if eff.After(now) || eff.Before(b.ValidFrom) {
		return nil, domain.ErrInvalidField
	}
	if _, err := tx.Exec(ctx, `UPDATE board_identity_bindings SET revoked_by=$1, revoked_at=$2, revocation_effective_at=$3, revocation_reason=$4
		WHERE binding_id=$5::uuid AND tenant_id=$6`, actorID, now, eff, strings.TrimSpace(req.Reason), id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	if b, err = getBindingTx(ctx, tx, tenantID, id, false); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, b); err != nil {
		return nil, err
	}
	return b, nil
}
