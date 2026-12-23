package store

// CTO directive ZS-FIN-CTO-003 Q1/Q2 (tracker TR-15b; migration 000032): the treasury transfer type register. See
// domain/r3q1_transfer_types.go.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

const typeEnablementColumns = `enablement_id::text, tenant_id, legal_entity_id, transfer_type, version, status, evidence_ref, reason,
	proposed_by, decided_by, decided_at, decision_note, revoked_by, revoked_at, revoke_reason, created_at`

func scanTypeEnablement(row pgx.Row, e *domain.TransferTypeEnablement) error {
	return row.Scan(&e.EnablementID, &e.TenantID, &e.LegalEntityID, &e.TransferType, &e.Version, &e.Status, &e.EvidenceRef, &e.Reason,
		&e.ProposedBy, &e.DecidedBy, &e.DecidedAt, &e.DecisionNote, &e.RevokedBy, &e.RevokedAt, &e.RevokeReason, &e.CreatedAt)
}

// lockTypeEnablementsForTransfer finds, and locks against a concurrent revocation, the active enablements a transfer's
// approval relies on: its paying entity's, and for INTERCOMPANY_FUNDING its receiving entity's too.
func lockTypeEnablementsForTransfer(ctx context.Context, tx pgx.Tx, t *domain.TreasuryTransfer) (source, target string, err error) {
	entityOf := func(accountID string) (string, error) {
		var e string
		err := tx.QueryRow(ctx, `SELECT legal_entity_id FROM bank_accounts WHERE tenant_id = $1 AND bank_account_id::text = $2`, t.TenantID, accountID).Scan(&e)
		return e, err
	}
	active := func(entity string) (string, error) {
		var id string
		err := tx.QueryRow(ctx, `SELECT enablement_id::text FROM transfer_type_enablements
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND transfer_type = $3 AND status = 'ACTIVE' FOR SHARE`, t.TenantID, entity, t.TransferType).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("%w: %s for legal entity %s", domain.ErrTransferTypeNotEnabled, t.TransferType, entity)
		}
		return id, err
	}
	src, err := entityOf(t.SourceBankAccountID)
	if err != nil {
		return "", "", err
	}
	if source, err = active(src); err != nil {
		return "", "", err
	}
	if t.TransferType == domain.TransferTypeIntercompanyFund {
		tgt, err := entityOf(t.TargetBankAccountID)
		if err != nil {
			return "", "", err
		}
		if target, err = active(tgt); err != nil {
			return "", "", err
		}
	}
	return source, target, nil
}

// TransferTypeEnablementsActive reports whether every enablement a transfer's approval relied on is still active (Q1:
// "policy revoked after approval blocks execution").
func (s *PgStore) TransferTypeEnablementsActive(ctx context.Context, tenantID string, ids ...string) (bool, error) {
	var want, active int
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		for _, id := range ids {
			if id == "" {
				continue
			}
			want++
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM transfer_type_enablements WHERE tenant_id = $1 AND enablement_id::text = $2 AND status = 'ACTIVE'`,
				tenantID, id).Scan(&n); err != nil {
				return err
			}
			active += n
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return want > 0 && active == want, nil
}

// ProposeTypeEnablement proposes enabling a type for a legal entity; idempotent on the request key.
func (s *PgStore) ProposeTypeEnablement(ctx context.Context, p domain.ProposeTypeEnablementParams) (*domain.TransferTypeEnablement, bool, error) {
	var e domain.TransferTypeEnablement
	created := false
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		err := scanTypeEnablement(tx.QueryRow(ctx, `SELECT `+typeEnablementColumns+` FROM transfer_type_enablements WHERE tenant_id = $1 AND request_key = $2`,
			p.TenantID, p.RequestKey), &e)
		if err == nil {
			if e.LegalEntityID != p.LegalEntityID || e.TransferType != p.TransferType || e.EvidenceRef != p.EvidenceRef || e.Reason != p.Reason {
				return fmt.Errorf("%w: the Idempotency-Key was used for another proposal", domain.ErrTypeEnablementInvalid)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// One change at a time per entity and type; serialised by the advisory lock so versions do not collide.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('type-enablement:' || $1::text || ':' || $2::text || ':' || $3::text))`,
			p.TenantID, p.LegalEntityID, p.TransferType); err != nil {
			return err
		}
		var pending int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM transfer_type_enablements WHERE tenant_id = $1 AND legal_entity_id = $2 AND transfer_type = $3 AND status = 'PENDING_APPROVAL'`,
			p.TenantID, p.LegalEntityID, p.TransferType).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return domain.ErrTypeEnablementPending
		}
		if err := scanTypeEnablement(tx.QueryRow(ctx, `
			INSERT INTO transfer_type_enablements (tenant_id, legal_entity_id, transfer_type, version, evidence_ref, reason, request_key, proposed_by)
			SELECT $1::text, $2::text, $3::text, COALESCE(max(version), 0) + 1, $4::text, $5::text, $6::text, $7::text FROM transfer_type_enablements
			 WHERE tenant_id = $1::text AND legal_entity_id = $2::text AND transfer_type = $3::text
			RETURNING `+typeEnablementColumns,
			p.TenantID, p.LegalEntityID, p.TransferType, p.EvidenceRef, p.Reason, p.RequestKey, p.ProposedBy), &e); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return nil, false, typeEnablementStoreErr(err)
	}
	return &e, created, nil
}

// DecideTypeEnablement approves (ACTIVE, replacing any active version, which becomes REVOKED) or rejects a pending
// enablement, by someone other than its proposer.
func (s *PgStore) DecideTypeEnablement(ctx context.Context, p domain.DecideTypeEnablementParams) (*domain.TransferTypeEnablement, error) {
	var e domain.TransferTypeEnablement
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		err := scanTypeEnablement(tx.QueryRow(ctx, `SELECT `+typeEnablementColumns+` FROM transfer_type_enablements
			WHERE tenant_id = $1 AND enablement_id::text = $2 FOR UPDATE`, p.TenantID, p.EnablementID), &e)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrTypeEnablementNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case e.Status != domain.TypeEnablementPending:
			return domain.ErrTypeEnablementNotPending
		case e.ProposedBy == p.DeciderID:
			return domain.ErrTypeEnablementSelfApproval
		}
		status := domain.TypeEnablementRejected
		if p.Approve {
			status = domain.TypeEnablementActive
			// A new version replaces the active one.
			if _, err := tx.Exec(ctx, `UPDATE transfer_type_enablements SET status = 'REVOKED', revoked_by = $4, revoked_at = now(),
				revoke_reason = 'replaced by version ' || $5::text
				WHERE tenant_id = $1 AND legal_entity_id = $2 AND transfer_type = $3 AND status = 'ACTIVE'`,
				p.TenantID, e.LegalEntityID, e.TransferType, p.DeciderID, fmt.Sprint(e.Version)); err != nil {
				return err
			}
		}
		return scanTypeEnablement(tx.QueryRow(ctx, `UPDATE transfer_type_enablements SET status = $3, decided_by = $4, decided_at = now(), decision_note = $5
			WHERE tenant_id = $1 AND enablement_id::text = $2 AND status = 'PENDING_APPROVAL' RETURNING `+typeEnablementColumns,
			p.TenantID, p.EnablementID, status, p.DeciderID, p.Note), &e)
	})
	if err != nil {
		return nil, typeEnablementStoreErr(err)
	}
	return &e, nil
}

// RevokeTypeEnablement ends an active enablement: transfers approved under it can no longer be released.
func (s *PgStore) RevokeTypeEnablement(ctx context.Context, p domain.RevokeTypeEnablementParams) (*domain.TransferTypeEnablement, error) {
	var e domain.TransferTypeEnablement
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		return scanTypeEnablement(tx.QueryRow(ctx, `UPDATE transfer_type_enablements SET status = 'REVOKED', revoked_by = $3, revoked_at = now(), revoke_reason = $4
			WHERE tenant_id = $1 AND enablement_id::text = $2 AND status = 'ACTIVE' RETURNING `+typeEnablementColumns,
			p.TenantID, p.EnablementID, p.RevokedBy, p.Reason), &e)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.GetTypeEnablement(ctx, p.TenantID, p.EnablementID); gerr != nil {
			return nil, gerr
		}
		return nil, domain.ErrTypeEnablementNotActive
	}
	if err != nil {
		return nil, typeEnablementStoreErr(err)
	}
	return &e, nil
}

// GetTypeEnablement reads one enablement.
func (s *PgStore) GetTypeEnablement(ctx context.Context, tenantID, id string) (*domain.TransferTypeEnablement, error) {
	var e domain.TransferTypeEnablement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanTypeEnablement(tx.QueryRow(ctx, `SELECT `+typeEnablementColumns+` FROM transfer_type_enablements WHERE tenant_id = $1 AND enablement_id::text = $2`,
			tenantID, id), &e)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrTypeEnablementNotFound
	}
	if err != nil {
		return nil, typeEnablementStoreErr(err)
	}
	return &e, nil
}

// ListTypeEnablements is a legal entity's register, every version, newest first.
func (s *PgStore) ListTypeEnablements(ctx context.Context, tenantID, legalEntityID string) ([]domain.TransferTypeEnablement, error) {
	out := []domain.TransferTypeEnablement{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+typeEnablementColumns+` FROM transfer_type_enablements WHERE tenant_id = $1 AND legal_entity_id = $2
			ORDER BY transfer_type, version DESC`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.TransferTypeEnablement
			if err := scanTypeEnablement(rows, &e); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, typeEnablementStoreErr(err)
	}
	return out, nil
}

func typeEnablementStoreErr(err error) error {
	for _, sentinel := range []error{domain.ErrTypeEnablementNotFound, domain.ErrTypeEnablementNotPending, domain.ErrTypeEnablementNotActive,
		domain.ErrTypeEnablementSelfApproval, domain.ErrTypeEnablementPending, domain.ErrTypeEnablementInvalid} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}
