package store

// Restricted cash (tracker TR-09, treasury A14/B37; CTO directive
// ZS-FIN-CTO-002 T12). The account's restriction register: requests to
// restrict, release (or supersede) and attest, each decided by a second
// person. What is restricted, and whether that is known at all, is derived
// from the approved requests here; it is never typed in by a caller.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/treasury-svc/internal/domain"
)

const restrictionRequestColumns = `
	request_id::text, tenant_id, legal_entity_id, bank_account_id::text, action, COALESCE(target_request_id::text, ''),
	COALESCE(restriction_type, ''), COALESCE(currency_code, ''), amount::text, excluded_by_bank,
	to_char(effective_from, 'YYYY-MM-DD'), COALESCE(to_char(effective_to, 'YYYY-MM-DD'), ''), evidence_ref, reason, status,
	proposed_by_principal_id, proposed_at, COALESCE(decided_by_principal_id, ''), decided_at, COALESCE(decision_reason, '')`

func scanRestrictionRequest(row pgx.Row, r *domain.RestrictionRequest) error {
	return row.Scan(&r.RequestID, &r.TenantID, &r.LegalEntityID, &r.BankAccountID, &r.Action, &r.TargetRequestID,
		&r.RestrictionType, &r.CurrencyCode, &r.Amount, &r.ExcludedByBank,
		&r.EffectiveFrom, &r.EffectiveTo, &r.EvidenceRef, &r.Reason, &r.Status,
		&r.ProposedBy, &r.ProposedAt, &r.DecidedBy, &r.DecidedAt, &r.DecisionReason)
}

// utcDate is the calendar date restrictions are in force on: effective dates
// are UTC dates.
func utcDate(t time.Time) string { return t.UTC().Format("2006-01-02") }

// restrictedAmountSQL sums what is restricted on the accounts $2 on date $3:
// approved restrictions in force and not yet ended by an approved release or
// supersession dated on or before $3, plus new restrictions still awaiting
// approval (counted until rejected: a commitment is not funded from cash
// someone has said is pledged while the approver looks). A pending
// supersession is not counted; the restriction it would replace still is.
// Amounts the bank already excludes from available balance are not
// deducted again.
const restrictedAmountSQL = `
	SELECT COALESCE(SUM(r.amount), 0)::text FROM bank_account_restriction_requests r
	WHERE r.tenant_id = $1 AND r.bank_account_id::text = ANY($2::text[]) AND r.action = 'RESTRICT'
	  AND NOT r.excluded_by_bank
	  AND (r.status = 'APPROVED' OR (r.status = 'PENDING_APPROVAL' AND r.target_request_id IS NULL))
	  AND r.effective_from <= $3::date AND (r.effective_to IS NULL OR r.effective_to >= $3::date)
	  AND NOT EXISTS (SELECT 1 FROM bank_account_restriction_requests c
	                  WHERE c.tenant_id = r.tenant_id AND c.target_request_id = r.request_id
	                    AND c.status = 'APPROVED' AND c.effective_from <= $3::date)`

// unknownAccountsSQL lists the accounts of $2 with no approved attestation in
// force on $3 (none, or every one released by then).
const unknownAccountsSQL = `
	SELECT a.id FROM unnest($2::text[]) AS a(id)
	WHERE NOT EXISTS (
		SELECT 1 FROM bank_account_restriction_requests t
		WHERE t.tenant_id = $1 AND t.bank_account_id::text = a.id AND t.action = 'ATTEST' AND t.status = 'APPROVED'
		  AND t.effective_from <= $3::date
		  AND NOT EXISTS (SELECT 1 FROM bank_account_restriction_requests c
		                  WHERE c.tenant_id = t.tenant_id AND c.target_request_id = t.request_id
		                    AND c.status = 'APPROVED' AND c.effective_from <= $3::date))
	ORDER BY a.id`

// accountsRestrictions is the restriction side of accountIDs on the UTC date
// of at, read in the caller's transaction.
func accountsRestrictions(ctx context.Context, tx pgx.Tx, tenantID string, accountIDs []string, at time.Time) (domain.EntityRestrictions, error) {
	out := domain.EntityRestrictions{RestrictedAmount: "0"}
	if len(accountIDs) == 0 {
		return out, nil
	}
	day := utcDate(at)
	if err := tx.QueryRow(ctx, restrictedAmountSQL, tenantID, accountIDs, day).Scan(&out.RestrictedAmount); err != nil {
		return out, fmt.Errorf("read restricted amount: %w", err)
	}
	rows, err := tx.Query(ctx, unknownAccountsSQL, tenantID, accountIDs, day)
	if err != nil {
		return out, fmt.Errorf("read restriction attestations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out.UnknownAccounts = append(out.UnknownAccounts, id)
	}
	return out, rows.Err()
}

// entityRestrictions is accountsRestrictions over the entity's ACTIVE
// accounts in currencyCode: the accounts a cash position is composed of.
func entityRestrictions(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, currencyCode string, at time.Time) (domain.EntityRestrictions, error) {
	rows, err := tx.Query(ctx, `SELECT bank_account_id::text FROM bank_accounts
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND upper(currency_code) = upper($3) AND account_status = 'ACTIVE'
		ORDER BY bank_account_id`, tenantID, legalEntityID, currencyCode)
	if err != nil {
		return domain.EntityRestrictions{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return domain.EntityRestrictions{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.EntityRestrictions{}, err
	}
	return accountsRestrictions(ctx, tx, tenantID, ids, at)
}

// GetEntityRestrictions is entityRestrictions in its own transaction, for
// read paths (effective cash).
func (s *PgStore) GetEntityRestrictions(ctx context.Context, tenantID, legalEntityID, currencyCode string, at time.Time) (domain.EntityRestrictions, error) {
	var out domain.EntityRestrictions
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = entityRestrictions(ctx, tx, tenantID, legalEntityID, currencyCode, at)
		return err
	})
	return out, err
}

// GetAccountRestrictions is an account's register, newest first, with its
// restriction status and deductible amount now.
func (s *PgStore) GetAccountRestrictions(ctx context.Context, tenantID, bankAccountID string, at time.Time) (*domain.AccountRestrictions, error) {
	out := &domain.AccountRestrictions{BankAccountID: bankAccountID, Requests: []domain.RestrictionRequest{}}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM bank_accounts WHERE tenant_id = $1 AND bank_account_id::text = $2`, tenantID, bankAccountID).Scan(&one); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrBankAccountNotFound
			}
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+restrictionRequestColumns+` FROM bank_account_restriction_requests
			WHERE tenant_id = $1 AND bank_account_id::text = $2 ORDER BY proposed_at DESC, request_id`, tenantID, bankAccountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r domain.RestrictionRequest
			if err := scanRestrictionRequest(rows, &r); err != nil {
				rows.Close()
				return err
			}
			out.Requests = append(out.Requests, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		er, err := accountsRestrictions(ctx, tx, tenantID, []string{bankAccountID}, at)
		if err != nil {
			return err
		}
		out.RestrictedAmount = er.RestrictedAmount
		out.Status = domain.RestrictionStatusKnown
		if len(er.UnknownAccounts) > 0 {
			out.Status = domain.RestrictionStatusUnknown
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ProposeRestriction records a new PENDING_APPROVAL request. The
// Idempotency-Key is claimed in the same insert: the same key with the same
// request answers the first request (replayed true), with another request
// ErrRestrictionKeyReused.
func (s *PgStore) ProposeRestriction(ctx context.Context, p domain.ProposeRestrictionParams) (*domain.RestrictionRequest, bool, error) {
	if prior, hash, err := s.restrictionByKey(ctx, p.TenantID, p.RequestKey); err != nil {
		return nil, false, err
	} else if prior != nil {
		return replayRestriction(prior, hash, p)
	}
	var r domain.RestrictionRequest
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var legalEntityID, accountCurrency string
		err := tx.QueryRow(ctx, `SELECT legal_entity_id, currency_code FROM bank_accounts
			WHERE tenant_id = $1 AND bank_account_id::text = $2`, p.TenantID, p.BankAccountID).Scan(&legalEntityID, &accountCurrency)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrBankAccountNotFound
		}
		if err != nil {
			return err
		}
		if p.Action == domain.RestrictionActionRestrict && !strings.EqualFold(strings.TrimSpace(accountCurrency), p.CurrencyCode) {
			return fmt.Errorf("%w: a restriction is in the account's currency (%s)", domain.ErrRestrictionInvalid, accountCurrency)
		}
		if p.TargetRequestID != "" {
			if err := checkRestrictionTarget(ctx, tx, p.TenantID, p.BankAccountID, p.Action, p.TargetRequestID, p.EffectiveFrom); err != nil {
				return err
			}
		}
		var target, effectiveTo any
		if p.TargetRequestID != "" {
			target = p.TargetRequestID
		}
		if p.EffectiveTo != "" {
			effectiveTo = p.EffectiveTo
		}
		var restrictionType, currency, amount any
		if p.Action == domain.RestrictionActionRestrict {
			restrictionType, currency, amount = p.RestrictionType, p.CurrencyCode, string(p.Amount)
		}
		return scanRestrictionRequest(tx.QueryRow(ctx, `
			INSERT INTO bank_account_restriction_requests (
				request_id, tenant_id, legal_entity_id, bank_account_id, action, target_request_id,
				restriction_type, currency_code, amount, excluded_by_bank, effective_from, effective_to,
				evidence_ref, reason, proposed_by_principal_id, request_key, request_hash)
			VALUES ($1, $2, $3, $4::uuid, $5, $6::uuid, $7, $8, $9::numeric, $10, $11::date, $12::date, $13, $14, $15, $16, $17)
			RETURNING `+restrictionRequestColumns,
			uuid.NewString(), p.TenantID, legalEntityID, p.BankAccountID, p.Action, target,
			restrictionType, currency, amount, p.ExcludedByBank, p.EffectiveFrom, effectiveTo,
			p.EvidenceRef, p.Reason, p.ProposedBy, p.RequestKey, p.RequestHash), &r)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "bank_account_restriction_request_key":
			// A concurrent request under the same key won.
			prior, hash, lookupErr := s.restrictionByKey(ctx, p.TenantID, p.RequestKey)
			if lookupErr != nil || prior == nil {
				return nil, false, domain.ErrRestrictionKeyReused
			}
			return replayRestriction(prior, hash, p)
		case "idx_bank_account_restriction_one_pending_change", "idx_bank_account_restriction_one_approved_change":
			return nil, false, domain.ErrRestrictionChangePending
		case "idx_bank_account_restriction_no_duplicate":
			return nil, false, domain.ErrRestrictionDuplicate
		}
	}
	if err != nil {
		return nil, false, err
	}
	return &r, false, nil
}

// replayRestriction answers a repeated Idempotency-Key: the first request
// if this one asks for the same thing on the same account, otherwise
// ErrRestrictionKeyReused.
func replayRestriction(prior *domain.RestrictionRequest, priorHash string, p domain.ProposeRestrictionParams) (*domain.RestrictionRequest, bool, error) {
	if prior.BankAccountID != p.BankAccountID || priorHash != p.RequestHash {
		return nil, false, domain.ErrRestrictionKeyReused
	}
	return prior, true, nil
}

// restrictionByKey is the request recorded under an Idempotency-Key, and
// the hash of what it asked for; nil when there is none.
func (s *PgStore) restrictionByKey(ctx context.Context, tenantID, key string) (*domain.RestrictionRequest, string, error) {
	var r domain.RestrictionRequest
	var hash string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+restrictionRequestColumns+`, request_hash FROM bank_account_restriction_requests
			WHERE tenant_id = $1 AND request_key = $2`, tenantID, key)
		return row.Scan(&r.RequestID, &r.TenantID, &r.LegalEntityID, &r.BankAccountID, &r.Action, &r.TargetRequestID,
			&r.RestrictionType, &r.CurrencyCode, &r.Amount, &r.ExcludedByBank,
			&r.EffectiveFrom, &r.EffectiveTo, &r.EvidenceRef, &r.Reason, &r.Status,
			&r.ProposedBy, &r.ProposedAt, &r.DecidedBy, &r.DecidedAt, &r.DecisionReason, &hash)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &r, hash, nil
}

// checkRestrictionTarget checks what a RELEASE or a superseding RESTRICT
// names: an approved request on the same account, of a kind it can end,
// not already ended or about to be, and not ended before it began.
func checkRestrictionTarget(ctx context.Context, tx pgx.Tx, tenantID, bankAccountID, action, targetID, effectiveFrom string) error {
	if _, err := uuid.Parse(targetID); err != nil {
		return domain.ErrRestrictionTargetInvalid
	}
	var targetAction, targetStatus, targetFrom string
	err := tx.QueryRow(ctx, `SELECT action, status, to_char(effective_from, 'YYYY-MM-DD') FROM bank_account_restriction_requests
		WHERE tenant_id = $1 AND bank_account_id::text = $2 AND request_id::text = $3 FOR UPDATE`,
		tenantID, bankAccountID, targetID).Scan(&targetAction, &targetStatus, &targetFrom)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrRestrictionTargetInvalid
	}
	if err != nil {
		return err
	}
	if targetStatus != domain.RestrictionRequestApproved || targetAction == domain.RestrictionActionRelease ||
		(action == domain.RestrictionActionRestrict && targetAction != domain.RestrictionActionRestrict) {
		return domain.ErrRestrictionTargetInvalid
	}
	if effectiveFrom < targetFrom {
		return fmt.Errorf("%w: it cannot end before it began (%s)", domain.ErrRestrictionTargetInvalid, targetFrom)
	}
	var changed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_account_restriction_requests
		WHERE tenant_id = $1 AND target_request_id::text = $2 AND status IN ('PENDING_APPROVAL', 'APPROVED'))`,
		tenantID, targetID).Scan(&changed); err != nil {
		return err
	}
	if changed {
		return domain.ErrRestrictionChangePending
	}
	return nil
}

// DecideRestriction approves or rejects a pending request. The approver must
// not be the proposer (also the sod_ CHECK); the proposer may reject (withdraw)
// their own request. A repeat of the same decision by the same principal
// answers the recorded decision. Approval holds the account's liquidity
// lock, so a transfer decided at the same moment sees the register either
// before or after it, never half of it.
func (s *PgStore) DecideRestriction(ctx context.Context, p domain.DecideRestrictionParams) (*domain.RestrictionRequest, error) {
	p.Reason = strings.TrimSpace(p.Reason)
	var r domain.RestrictionRequest
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		if p.Approve {
			if err := lockSourceAccountLiquidity(ctx, tx, p.TenantID, p.BankAccountID); err != nil {
				return err
			}
		}
		if _, err := uuid.Parse(p.RequestID); err != nil {
			return domain.ErrRestrictionRequestNotFound
		}
		if err := scanRestrictionRequest(tx.QueryRow(ctx, `SELECT `+restrictionRequestColumns+` FROM bank_account_restriction_requests
			WHERE tenant_id = $1 AND bank_account_id::text = $2 AND request_id::text = $3 FOR UPDATE`,
			p.TenantID, p.BankAccountID, p.RequestID), &r); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRestrictionRequestNotFound
			}
			return err
		}
		want := domain.RestrictionRequestRejected
		if p.Approve {
			want = domain.RestrictionRequestApproved
		}
		if r.Status != domain.RestrictionRequestPending {
			if r.Status == want && r.DecidedBy == p.DeciderID {
				return nil // the same decision, repeated
			}
			return domain.ErrRestrictionRequestNotPending
		}
		if p.Approve && p.DeciderID == r.ProposedBy {
			return domain.ErrRestrictionSelfApproval
		}
		if !p.Approve && p.Reason == "" {
			return domain.ErrRestrictionReasonRequired
		}
		if p.Approve && r.TargetRequestID != "" {
			// The target cannot have changed: one pending change per target.
			// Re-read its state under the lock all the same.
			var targetStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM bank_account_restriction_requests
				WHERE tenant_id = $1 AND request_id::text = $2 FOR UPDATE`, p.TenantID, r.TargetRequestID).Scan(&targetStatus); err != nil {
				return err
			}
			if targetStatus != domain.RestrictionRequestApproved {
				return domain.ErrRestrictionTargetInvalid
			}
		}
		var reason any
		if p.Reason != "" {
			reason = p.Reason
		}
		if err := scanRestrictionRequest(tx.QueryRow(ctx, `UPDATE bank_account_restriction_requests
			SET status = $4, decided_by_principal_id = $5, decided_at = now(), decision_reason = $6
			WHERE tenant_id = $1 AND bank_account_id::text = $2 AND request_id::text = $3 AND status = 'PENDING_APPROVAL'
			RETURNING `+restrictionRequestColumns,
			p.TenantID, p.BankAccountID, p.RequestID, want, p.DeciderID, reason), &r); err != nil {
			return err
		}
		if !p.Approve {
			return nil
		}
		return s.enqueueRestrictionApproved(ctx, tx, &r)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.ConstraintName, "sod_") {
		return nil, domain.ErrRestrictionSelfApproval
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// enqueueRestrictionApproved publishes the approved change to the account's
// restrictions, in the approval's transaction. Its data carries no evidence
// reference or reason: those are restricted-cash detail, readable only with
// TREASURY_RESTRICTED_CASH_READ.
func (s *PgStore) enqueueRestrictionApproved(ctx context.Context, tx pgx.Tx, r *domain.RestrictionRequest) error {
	data := map[string]any{
		"request_id":               r.RequestID,
		"tenant_id":                r.TenantID,
		"bank_account_id":          r.BankAccountID,
		"action":                   r.Action,
		"target_request_id":        r.TargetRequestID,
		"effective_from":           r.EffectiveFrom,
		"effective_to":             r.EffectiveTo,
		"amount":                   string(r.Amount),
		"currency_code":            r.CurrencyCode,
		"proposed_by_principal_id": r.ProposedBy,
		"approved_by_principal_id": r.DecidedBy,
	}
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.bank-account-restriction.approved",
		Service:         "treasury-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        r.TenantID,
		LegalEntityID:   r.LegalEntityID,
		AggregateType:   "bank-account",
		AggregateID:     r.BankAccountID,
		CorrelationID:   r.RequestID,
		ActorID:         r.DecidedBy,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build bank-account-restriction.approved event: %w", err)
	}
	return outbox.Enqueue(ctx, tx, env)
}
