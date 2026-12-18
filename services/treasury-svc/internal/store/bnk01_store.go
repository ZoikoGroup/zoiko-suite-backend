// BNK-01's own persistence — ownership verification, metadata amendment,
// operational-status lifecycle and identifier-token rotation. Kept
// separate from pg_store.go's original bank-account CRUD to keep this
// capability's own scope self-contained, same pattern used elsewhere in
// this build for a service that gains a new capability without becoming
// a new service.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// VerifyBankAccountOwnership records ownership evidence, superseding
// whatever evidence row previously stood — "ownership verification state is
// orthogonal and versioned." TR-11: an account still in DRAFT or
// PENDING_VERIFICATION becomes ACTIVE in the same transaction ("Draft →
// PendingVerification → Active"); a SUSPENDED or ACTIVE one keeps its
// status. A CLOSED account cannot be verified. TR-12: the verifier is
// never the account's creator, and an account with no recorded creator
// cannot be verified at all.
func (s *PgStore) VerifyBankAccountOwnership(ctx context.Context, p domain.VerifyOwnershipParams) (*domain.OwnershipEvidence, error) {
	var evidence *domain.OwnershipEvidence
	acct := &domain.BankAccount{}
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+bankAccountColumns+` FROM bank_accounts WHERE bank_account_id = $1 AND tenant_id = $2 FOR UPDATE`,
			p.BankAccountID, p.TenantID)
		if err := scanBankAccount(row, acct); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrBankAccountNotFound
			}
			return err
		}
		// TR-18: the version the verifier decided on, checked on the locked
		// row before anything is written.
		if p.ExpectedVersion > 0 && acct.RowVersion != p.ExpectedVersion {
			return &domain.StaleAccountVersionError{Current: acct.RowVersion}
		}
		if acct.AccountStatus == domain.BankAccountClosed {
			return domain.ErrInvalidTransition
		}
		// TR-12, BNK-01 SoD: "Creator cannot approve own high-risk ownership
		// change". Checked here, on the locked row, for every verification,
		// re-verification included; migration 000020 refuses the same in the
		// database.
		creator := strings.TrimSpace(acct.CreatedByPrincipalID)
		if creator == "" {
			return domain.ErrAccountCreatorUnknown
		}
		if creator == strings.TrimSpace(p.VerifiedByPrincipalID) {
			return domain.ErrSelfVerificationForbidden
		}
		previousStatus := acct.AccountStatus

		row = tx.QueryRow(ctx, `
			INSERT INTO bank_account_ownership_evidence (evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id)
			VALUES ($1,$2,$3,$4,$5,$6)
			RETURNING evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id, verified_at, superseded_by`,
			uuid.New().String(), p.BankAccountID, p.TenantID, p.VerificationMethod, p.EvidenceRef, p.VerifiedByPrincipalID)
		var e domain.OwnershipEvidence
		if err := row.Scan(&e.EvidenceID, &e.BankAccountID, &e.TenantID, &e.VerificationMethod, &e.EvidenceRef, &e.VerifiedByPrincipalID, &e.VerifiedAt, &e.SupersededBy); err != nil {
			return err
		}
		evidence = &e

		_, err := tx.Exec(ctx, `
			UPDATE bank_account_ownership_evidence SET superseded_by = $1
			WHERE bank_account_id = $2 AND tenant_id = $3 AND evidence_id <> $1 AND superseded_by IS NULL`,
			e.EvidenceID, p.BankAccountID, p.TenantID)
		if err != nil {
			return err
		}
		if domain.ActivatesOnVerification(acct.AccountStatus) {
			row := tx.QueryRow(ctx, `
				UPDATE bank_accounts SET account_status = 'ACTIVE', updated_at = now()
				WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status IN ('DRAFT', 'PENDING_VERIFICATION')
				RETURNING `+bankAccountColumns, p.BankAccountID, p.TenantID)
			if err := scanBankAccount(row, acct); err != nil {
				return err
			}
			if err := s.recordAccountHistory(ctx, tx, acct, p.VerifiedByPrincipalID); err != nil {
				return err
			}
		} else {
			// TR-18: a re-verification changes the account's ownership
			// state, so it is a new version of the account too; a command
			// decided before it is refused as stale.
			row := tx.QueryRow(ctx, `
				UPDATE bank_accounts SET updated_at = now()
				WHERE bank_account_id = $1 AND tenant_id = $2
				RETURNING `+bankAccountColumns, p.BankAccountID, p.TenantID)
			if err := scanBankAccount(row, acct); err != nil {
				return err
			}
		}
		e.AccountRowVersion = acct.RowVersion
		// Enqueue bank_account.ownership_verified event
		return s.enqueueBankAccountEvent(ctx, tx, "ownership-verified", "bank_account.ownership_verified", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.VerifiedByPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id":         acct.BankAccountID,
			"tenant_id":               acct.TenantID,
			"legal_entity_id":         acct.LegalEntityID,
			"account_status":          acct.AccountStatus,
			"previous_account_status": previousStatus,
			"evidence_id":             e.EvidenceID,
			"verification_method":     e.VerificationMethod,
		})
	})
	if errors.Is(err, domain.ErrBankAccountNotFound) {
		return nil, domain.ErrBankAccountNotFound
	}
	if errors.Is(err, domain.ErrInvalidTransition) || errors.Is(err, domain.ErrAccountCreatorUnknown) || errors.Is(err, domain.ErrSelfVerificationForbidden) ||
		errors.Is(err, domain.ErrStaleAccountVersion) {
		return nil, err
	}
	if err != nil {
		s.log.Error("pg VerifyBankAccountOwnership failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return evidence, nil
}

func (s *PgStore) ListOwnershipEvidence(ctx context.Context, tenantID, bankAccountID string) ([]domain.OwnershipEvidence, error) {
	var out []domain.OwnershipEvidence
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id, verified_at, superseded_by
			FROM bank_account_ownership_evidence WHERE tenant_id = $1 AND bank_account_id = $2 ORDER BY verified_at DESC`, tenantID, bankAccountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.OwnershipEvidence
			if err := rows.Scan(&e.EvidenceID, &e.BankAccountID, &e.TenantID, &e.VerificationMethod, &e.EvidenceRef, &e.VerifiedByPrincipalID, &e.VerifiedAt, &e.SupersededBy); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// GetBankAccountAsOf returns the account's mutable-field values as they
// stood at asOf — the history row whose effective_at is the latest one
// not after asOf. Falls back to the live bank_accounts row when asOf is
// now-or-later, since the most recent history row and the live row are
// the same snapshot by construction (recordAccountHistory runs in the
// same transaction as every mutation). Returns (nil, nil) if the account
// doesn't exist, or existed but not yet as of asOf (a genuinely later
// creation), mirroring GetBankAccount's own not-found convention.
func (s *PgStore) GetBankAccountAsOf(ctx context.Context, tenantID, bankAccountID string, asOf time.Time) (*domain.AccountHistoryEntry, error) {
	var e domain.AccountHistoryEntry
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT history_id, bank_account_id, tenant_id, account_name, masked_account_number, bank_identifier,
			       account_status, branch_ref, country, account_type, requested_operational_use, token_version,
			       changed_by_principal_id, suspend_reason, close_reason, effective_at, superseded_by
			FROM bank_account_history
			WHERE bank_account_id = $1 AND tenant_id = $2 AND effective_at <= $3
			ORDER BY effective_at DESC
			LIMIT 1`,
			bankAccountID, tenantID, asOf)
		if err := row.Scan(&e.HistoryID, &e.BankAccountID, &e.TenantID, &e.AccountName, &e.MaskedAccountNumber, &e.BankIdentifier,
			&e.AccountStatus, &e.BranchRef, &e.Country, &e.AccountType, &e.RequestedOperationalUse, &e.TokenVersion,
			&e.ChangedByPrincipalID, &e.SuspendReason, &e.CloseReason, &e.EffectiveAt, &e.SupersededBy); err != nil {
			return err
		}
		e.MaskedAccountNumber = domain.DisplayMaskedAccountNumber(e.MaskedAccountNumber) // TR-13, as scanBankAccount
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &e, nil
}

// IsOwnershipVerified is the derived fact BNK-06/BNK-09 (or any future
// caller) should check before treating an account as usable for
// protected outbound use — the doc's own negative path "unverified
// account used for payment." True iff at least one non-superseded
// evidence row exists.
func (s *PgStore) IsOwnershipVerified(ctx context.Context, tenantID, bankAccountID string) (bool, error) {
	var verified bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM bank_account_ownership_evidence WHERE tenant_id = $1 AND bank_account_id = $2 AND superseded_by IS NULL)`,
			tenantID, bankAccountID).Scan(&verified)
	})
	if err != nil {
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return verified, nil
}

// AmendBankAccountMetadata changes the supplied fields only — an empty one
// keeps its current value, in the same statement, so nothing read earlier
// can be written back stale. bank_identifier is never touched here: it
// changes only through RotateAccountIdentifierToken.
func (s *PgStore) AmendBankAccountMetadata(ctx context.Context, p domain.AmendBankAccountMetadataParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts SET
				account_name = COALESCE(NULLIF($3, ''), account_name),
				branch_ref   = COALESCE(NULLIF($4, ''), branch_ref),
				country      = COALESCE(NULLIF($5, ''), country),
				account_type = COALESCE(NULLIF($6, ''), account_type),
				updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status IN ('DRAFT','PENDING_VERIFICATION','ACTIVE','SUSPENDED')
				AND ($7::bigint = 0 OR row_version = $7)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.AccountName, p.BranchRef, p.Country, p.AccountType, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.metadata_amended event
		return s.enqueueBankAccountEvent(ctx, tx, "metadata-amended", "bank_account.metadata_amended", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id": acct.BankAccountID,
			"tenant_id":       acct.TenantID,
			"legal_entity_id": acct.LegalEntityID,
			"account_status":  acct.AccountStatus,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

func (s *PgStore) ChangeOperationalUse(ctx context.Context, p domain.ChangeOperationalUseParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts SET requested_operational_use = $3, updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status IN ('DRAFT','PENDING_VERIFICATION','ACTIVE','SUSPENDED')
				AND ($4::bigint = 0 OR row_version = $4)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.RequestedOperationalUse, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.operational_use_changed event
		return s.enqueueBankAccountEvent(ctx, tx, "operational-use-changed", "bank_account.operational_use_changed", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id":           acct.BankAccountID,
			"tenant_id":                 acct.TenantID,
			"legal_entity_id":           acct.LegalEntityID,
			"account_status":            acct.AccountStatus,
			"requested_operational_use": acct.RequestedOperationalUse,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

func (s *PgStore) SuspendBankAccount(ctx context.Context, p domain.SuspendAccountParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts SET account_status = 'SUSPENDED', suspend_reason = $3, updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status = 'ACTIVE'
				AND ($4::bigint = 0 OR row_version = $4)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.Reason, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.suspended event
		return s.enqueueBankAccountEvent(ctx, tx, "suspended", "bank_account.suspended", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id": acct.BankAccountID,
			"tenant_id":       acct.TenantID,
			"legal_entity_id": acct.LegalEntityID,
			"account_status":  acct.AccountStatus,
			"suspend_reason":  acct.SuspendReason,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

func (s *PgStore) ReactivateBankAccount(ctx context.Context, p domain.ReactivateAccountParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts SET account_status = 'ACTIVE', suspend_reason = '', updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status = 'SUSPENDED'
				AND ($3::bigint = 0 OR row_version = $3)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.reactivated event
		return s.enqueueBankAccountEvent(ctx, tx, "reactivated", "bank_account.reactivated", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id": acct.BankAccountID,
			"tenant_id":       acct.TenantID,
			"legal_entity_id": acct.LegalEntityID,
			"account_status":  acct.AccountStatus,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

func (s *PgStore) CloseBankAccount(ctx context.Context, p domain.CloseAccountParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts SET account_status = 'CLOSED', close_reason = $3, updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status IN ('DRAFT','PENDING_VERIFICATION','ACTIVE','SUSPENDED')
				AND ($4::bigint = 0 OR row_version = $4)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.Reason, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.closed event
		return s.enqueueBankAccountEvent(ctx, tx, "closed", "bank_account.closed", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id": acct.BankAccountID,
			"tenant_id":       acct.TenantID,
			"legal_entity_id": acct.LegalEntityID,
			"account_status":  acct.AccountStatus,
			"close_reason":    acct.CloseReason,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

// RotateAccountIdentifierToken is the ONLY legitimate path that can
// change masked_account_number/bank_identifier — migration 000003's own
// trigger requires token_version to increment by exactly 1 whenever
// either field changes, which this query does atomically with the CAS
// status check.
func (s *PgStore) RotateAccountIdentifierToken(ctx context.Context, p domain.RotateAccountTokenParams) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE bank_accounts
			SET masked_account_number = $3, bank_identifier = $4, token_version = token_version + 1, updated_at = now()
			WHERE bank_account_id = $1 AND tenant_id = $2 AND account_status <> 'CLOSED'
				AND ($5::bigint = 0 OR row_version = $5)
			RETURNING `+bankAccountColumns,
			p.BankAccountID, p.TenantID, p.NewMaskedAccountNumber, p.NewBankIdentifier, p.ExpectedVersion,
		)
		if err := scanBankAccount(row, &acct); err != nil {
			return err
		}
		// p.NewAccountNumberToken is set by the handler only when
		// TOKENIZATION_ENFORCED. scanBankAccount's RETURNING projection
		// above read the PRIOR current token row (if any) into
		// acct.AccountNumberToken; insertIdentifierToken below writes the
		// new one and supersedes that prior row in the same transaction as
		// this UPDATE, so the account is never left pointing at a stale
		// token.
		if p.NewAccountNumberToken != "" {
			acct.AccountNumberToken = p.NewAccountNumberToken
			if err := insertIdentifierToken(ctx, tx, &acct, "ROTATION"); err != nil {
				return err
			}
		}
		if err := s.recordAccountHistory(ctx, tx, &acct, p.ActorPrincipalID); err != nil {
			return err
		}
		// Enqueue bank_account.token_rotated event
		return s.enqueueBankAccountEvent(ctx, tx, "token-rotated", "bank_account.token_rotated", p.TenantID, acct.LegalEntityID, p.BankAccountID, p.ActorPrincipalID, p.CorrelationID, map[string]any{
			"bank_account_id": acct.BankAccountID,
			"tenant_id":       acct.TenantID,
			"legal_entity_id": acct.LegalEntityID,
			"account_status":  acct.AccountStatus,
			"token_version":   acct.TokenVersion,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidErr(ctx, p.BankAccountID, p.ExpectedVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &acct, nil
}

// recordAccountHistory inserts a new append-only snapshot of acct's
// current mutable fields and supersedes whatever history row previously
// stood for this account — the same insert-then-supersede pattern
// VerifyBankAccountOwnership already uses for ownership evidence. Called
// in the same transaction as the UPDATE that produced acct, by every
// BNK-01 command that can change a versioned field.
func (s *PgStore) recordAccountHistory(ctx context.Context, tx pgx.Tx, acct *domain.BankAccount, actorPrincipalID string) error {
	var historyID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO bank_account_history (
			history_id, bank_account_id, tenant_id, account_name, masked_account_number, bank_identifier,
			account_status, branch_ref, country, account_type, requested_operational_use, token_version,
			changed_by_principal_id, suspend_reason, close_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		RETURNING history_id`,
		uuid.New().String(), acct.BankAccountID, acct.TenantID, acct.AccountName, acct.MaskedAccountNumber, acct.BankIdentifier,
		acct.AccountStatus, acct.BranchRef, acct.Country, acct.AccountType, acct.RequestedOperationalUse, acct.TokenVersion,
		actorPrincipalID, acct.SuspendReason, acct.CloseReason,
	).Scan(&historyID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		UPDATE bank_account_history SET superseded_by = $1
		WHERE bank_account_id = $2 AND history_id <> $1 AND superseded_by IS NULL`,
		historyID, acct.BankAccountID)
	return err
}

// notFoundOrInvalidErr mirrors notFoundOrInvalid but returns the actual
// sentinel the handler expects (ErrBankAccountNotFound vs
// ErrInvalidTransition) rather than a nil-signals-not-found convention —
// used by every CAS method in this file. TR-18: an account whose version
// is not the one the command named is reported stale, with its current
// version, before its status is considered: the caller must reload either way.
func (s *PgStore) notFoundOrInvalidErr(ctx context.Context, bankAccountID string, expectedVersion int64) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	acct, err := s.withRLSGetAccount(ctx, tenantID, bankAccountID)
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if acct == nil {
		return domain.ErrBankAccountNotFound
	}
	if expectedVersion > 0 && acct.RowVersion != expectedVersion {
		return &domain.StaleAccountVersionError{Current: acct.RowVersion}
	}
	return domain.ErrInvalidTransition
}

func (s *PgStore) withRLSGetAccount(ctx context.Context, tenantID, bankAccountID string) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+bankAccountColumns+` FROM bank_accounts WHERE bank_account_id = $1 AND tenant_id = $2`, bankAccountID, tenantID)
		return scanBankAccount(row, &acct)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

// RecordBankAccountSensitiveRead records that a real account number was
// revealed (TR-14; BNK-01 NFR "sensitive-data retrieval low volume and
// separately monitored"; evidence "actor/approver and reason"): a
// bank_account.sensitive_read event naming the reader, the purpose, the
// authorization decision and any just-in-time session. The number is never
// in it. The caller reveals nothing unless this succeeds.
func (s *PgStore) RecordBankAccountSensitiveRead(ctx context.Context, e domain.SensitiveReadEvidence) error {
	err := s.withRLS(ctx, e.TenantID, func(tx pgx.Tx) error {
		return s.enqueueBankAccountEvent(ctx, tx, "sensitive-read", "bank_account.sensitive_read", e.TenantID, e.LegalEntityID, e.BankAccountID, e.PrincipalID, e.CorrelationID, map[string]any{
			"bank_account_id":       e.BankAccountID,
			"tenant_id":             e.TenantID,
			"legal_entity_id":       e.LegalEntityID,
			"read_by_principal_id":  e.PrincipalID,
			"purpose":               e.Purpose,
			"access_decision_id":    e.AccessDecisionID,
			"privileged_session_id": e.PrivilegedSessionID,
		})
	})
	if err != nil {
		s.log.Error("pg RecordBankAccountSensitiveRead failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}
