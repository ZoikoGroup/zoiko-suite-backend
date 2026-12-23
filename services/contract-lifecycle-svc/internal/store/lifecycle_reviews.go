package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

const reviewColumns = `review_id, contract_id, review_kind, contract_version, status, requested_by, requested_at, decided_by, decided_at, decision_note`

func scanReview(row pgx.Row) (*domain.ContractReview, error) {
	var r domain.ContractReview
	if err := row.Scan(&r.ReviewID, &r.ContractID, &r.ReviewKind, &r.ContractVersion, &r.Status, &r.RequestedBy, &r.RequestedAt,
		&r.DecidedBy, &r.DecidedAt, &r.DecisionNote); err != nil {
		return nil, err
	}
	return &r, nil
}

func listReviews(ctx context.Context, tx pgx.Tx, contractID string) ([]domain.ContractReview, error) {
	rows, err := tx.Query(ctx, `SELECT `+reviewColumns+` FROM contract_reviews WHERE tenant_id=$1 AND contract_id=$2
		ORDER BY requested_at, review_id`, middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ContractReview{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// RequestReview asks for one kind of review of the contract as it stands now. A review belongs to the version it
// was requested at: any later change to the contract leaves it behind and approval needs a fresh one.
func (s *PgStore) RequestReview(ctx context.Context, contractID string, r domain.RequestReviewRequest, a Audit) (*domain.ContractReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusDraft && c.Status != domain.ContractStatusReview {
		return nil, domain.ErrReviewContractStatus
	}
	var open int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM contract_reviews WHERE tenant_id=$1 AND contract_id=$2 AND review_kind=$3
		AND contract_version=$4 AND status IN ('REQUESTED','APPROVED')`, c.TenantID, contractID, r.ReviewKind, c.Version).Scan(&open); err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, domain.ErrReviewDuplicate
	}
	rv, err := scanReview(tx.QueryRow(ctx, `
		INSERT INTO contract_reviews (review_id, tenant_id, contract_id, legal_entity_id, review_kind, contract_version, requested_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING `+reviewColumns,
		"crv-"+uuid.NewString(), c.TenantID, contractID, c.LegalEntityID, r.ReviewKind, c.Version, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.review_requested", c, a, rv); err != nil {
		return nil, err
	}
	return rv, tx.Commit(ctx)
}

// GetContractReview reads one review of a contract.
func (s *PgStore) GetContractReview(ctx context.Context, contractID, reviewID string) (*domain.ContractReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rv, err := scanReview(tx.QueryRow(ctx, `SELECT `+reviewColumns+` FROM contract_reviews WHERE review_id=$1 AND contract_id=$2 AND tenant_id=$3`,
		reviewID, contractID, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrReviewNotFound
	}
	return rv, err
}

// DecideReview records a reviewer's decision. The reviewer is never the principal who requested the review.
func (s *PgStore) DecideReview(ctx context.Context, contractID, reviewID string, r domain.DecideReviewRequest, a Audit) (*domain.ContractReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	cur, err := scanReview(tx.QueryRow(ctx, `SELECT `+reviewColumns+` FROM contract_reviews
		WHERE review_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`, reviewID, contractID, c.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrReviewNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.Status != "REQUESTED" {
		return nil, domain.ErrReviewNotDecidable
	}
	if cur.RequestedBy == a.ActorID {
		return nil, domain.ErrReviewSelfDecision
	}
	rv, err := scanReview(tx.QueryRow(ctx, `
		UPDATE contract_reviews SET status=$1, decided_by=$2, decided_at=now(), decision_note=$3
		 WHERE review_id=$4 AND contract_id=$5 AND tenant_id=$6 RETURNING `+reviewColumns,
		r.Decision, a.ActorID, r.Note, reviewID, contractID, c.TenantID))
	if err != nil {
		return nil, err
	}
	// An approved JURISDICTION review of the contract's current version is what certifies its jurisdiction. A review
	// of an older version certifies nothing.
	if rv.ReviewKind == "JURISDICTION" && rv.Status == "APPROVED" && rv.ContractVersion == c.Version {
		at := time.Now().UTC()
		if rv.DecidedAt != nil {
			at = *rv.DecidedAt
		}
		if err := certifyProfileTx(ctx, tx, c, rv.ReviewID, a.ActorID, at); err != nil {
			return nil, err
		}
	}
	if err := s.emitFact(ctx, tx, "contract.review_decided", c, a, rv); err != nil {
		return nil, err
	}
	return rv, tx.Commit(ctx)
}

// ReviewRequirements reports what the tenant's policies ask of this contract and which of it is satisfied at the
// contract's current version.
func (s *PgStore) ReviewRequirements(ctx context.Context, contractID string) (*domain.ReviewRequirements, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContractShared(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	// total_value matters to the policies, and lockContractShared reads it.
	req, err := requiredReviewKinds(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	done, err := approvedReviewKinds(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	out := &domain.ReviewRequirements{ContractID: contractID, ContractVersion: c.Version,
		Required: []string{}, Satisfied: []string{}, Outstanding: []string{}}
	for _, k := range req {
		out.Required = append(out.Required, k)
		if done[k] {
			out.Satisfied = append(out.Satisfied, k)
		} else {
			out.Outstanding = append(out.Outstanding, k)
		}
	}
	if out.Reviews, err = listReviews(ctx, tx, contractID); err != nil {
		return nil, err
	}
	if out.Policies, err = listPolicies(ctx, tx, c.TenantID, false); err != nil {
		return nil, err
	}
	return out, nil
}

// ---- clause links ----

const clauseLinkColumns = `link_id, contract_id, clause_id, clause_check, clause_version, clause_status, clause_text_hash,
	position, linked_by, linked_at, removed_at, removed_by, removal_reason,
	contract_version, deviation, risk_level, risk_check, risk_check_reason`

func scanClauseLink(row pgx.Row) (*domain.ContractClause, error) {
	var l domain.ContractClause
	if err := row.Scan(&l.LinkID, &l.ContractID, &l.ClauseID, &l.ClauseCheck, &l.ClauseVersion, &l.ClauseStatus, &l.ClauseTextHash,
		&l.Position, &l.LinkedBy, &l.LinkedAt, &l.RemovedAt, &l.RemovedBy, &l.RemovalReason,
		&l.ContractVersion, &l.Deviation, &l.RiskLevel, &l.RiskCheck, &l.RiskCheckReason); err != nil {
		return nil, err
	}
	return &l, nil
}

// LinkClause records that the contract is built from a clause, with what clause-template-svc said about it. The
// answer is stored, never assumed: NOT_CHECKED means it was not asked. Once the contract is approved the clause set
// is part of the approved version and is not changed.
func (s *PgStore) LinkClause(ctx context.Context, contractID string, r domain.LinkClauseRequest, snap domain.ClauseSnapshot, a Audit) (*domain.ContractClause, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusDraft && c.Status != domain.ContractStatusReview {
		return nil, domain.ErrClauseLinkContractState
	}
	if snap.Check == "" {
		snap.Check = "NOT_CHECKED"
	}
	// The risk level is only ever stored when clause-template-svc stated it; otherwise the link says why not.
	riskCheck, riskReason := "VERIFIED", (*string)(nil)
	if snap.Risk == nil {
		reason := snap.RiskReason
		if reason == "" {
			reason = "clause risk classification was not read from clause-template-svc"
		}
		riskCheck, riskReason = "NOT_CHECKED", &reason
	}
	l, err := scanClauseLink(tx.QueryRow(ctx, `
		INSERT INTO contract_clauses (link_id, tenant_id, contract_id, legal_entity_id, clause_id, clause_check, clause_version,
		       clause_status, clause_text_hash, position, linked_by, contract_version, deviation, risk_level, risk_check, risk_check_reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING `+clauseLinkColumns,
		"ccl-"+uuid.NewString(), c.TenantID, contractID, c.LegalEntityID, r.ClauseID, snap.Check, snap.Version, snap.Status,
		snap.TextHash, r.Position, a.ActorID, c.Version, r.Deviation, snap.Risk, riskCheck, riskReason))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, domain.ErrClauseLinkDuplicate
		}
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.clause_linked", c, a, l); err != nil {
		return nil, err
	}
	return l, tx.Commit(ctx)
}

func (s *PgStore) RemoveClauseLink(ctx context.Context, contractID, linkID, reason string, a Audit) (*domain.ContractClause, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusDraft && c.Status != domain.ContractStatusReview {
		return nil, domain.ErrClauseLinkContractState
	}
	var removed *string
	err = tx.QueryRow(ctx, `SELECT removed_by FROM contract_clauses WHERE link_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`,
		linkID, contractID, c.TenantID).Scan(&removed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrClauseLinkNotFound
	}
	if err != nil {
		return nil, err
	}
	if removed != nil {
		return nil, domain.ErrClauseLinkNotFound
	}
	l, err := scanClauseLink(tx.QueryRow(ctx, `
		UPDATE contract_clauses SET removed_at=now(), removed_by=$1, removal_reason=$2
		 WHERE link_id=$3 AND contract_id=$4 AND tenant_id=$5 RETURNING `+clauseLinkColumns,
		a.ActorID, reason, linkID, contractID, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.clause_removed", c, a, l); err != nil {
		return nil, err
	}
	return l, tx.Commit(ctx)
}

func (s *PgStore) ListClauseLinks(ctx context.Context, contractID string, includeRemoved bool) ([]domain.ContractClause, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.lockContractShared(ctx, tx, contractID); err != nil {
		return nil, err
	}
	q := `SELECT ` + clauseLinkColumns + ` FROM contract_clauses WHERE tenant_id=$1 AND contract_id=$2`
	if !includeRemoved {
		q += ` AND removed_at IS NULL`
	}
	rows, err := tx.Query(ctx, q+` ORDER BY position, linked_at, link_id`, middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ContractClause{}
	for rows.Next() {
		l, err := scanClauseLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ListClauseUsage lists the live links of one clause across the tenant's contracts: which contracts were built from
// it, and where each stands. An executed contract keeps the clause version it linked.
func (s *PgStore) ListClauseUsage(ctx context.Context, clauseID string) ([]domain.ClauseUsage, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT l.link_id, l.contract_id, l.clause_id, l.clause_check, l.clause_version, l.clause_status, l.clause_text_hash,
		       l.position, l.linked_by, l.linked_at, l.removed_at, l.removed_by, l.removal_reason,
		       l.contract_version, l.deviation, l.risk_level, l.risk_check, l.risk_check_reason, c.title, c.status
		  FROM contract_clauses l JOIN contracts c ON c.contract_id = l.contract_id AND c.tenant_id = l.tenant_id
		 WHERE l.tenant_id=$1 AND l.clause_id=$2 AND l.removed_at IS NULL ORDER BY l.linked_at`,
		middleware.GetTenantID(ctx), clauseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ClauseUsage{}
	for rows.Next() {
		var u domain.ClauseUsage
		if err := rows.Scan(&u.LinkID, &u.ContractID, &u.ClauseID, &u.ClauseCheck, &u.ClauseVersion, &u.ClauseStatus, &u.ClauseTextHash,
			&u.Position, &u.LinkedBy, &u.LinkedAt, &u.RemovedAt, &u.RemovedBy, &u.RemovalReason,
			&u.ContractVersion, &u.Deviation, &u.RiskLevel, &u.RiskCheck, &u.RiskCheckReason, &u.ContractTitle, &u.ContractStatus); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
