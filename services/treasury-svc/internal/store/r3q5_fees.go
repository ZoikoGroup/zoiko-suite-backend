package store

// CTO directive ZS-FIN-CTO-003 Q5–Q7 (tracker TR-15b; migration 000034): the fee policy register and the fee basis an
// approval fixes. See domain/r3q5_fees.go.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

const feePolicyColumns = `policy_id::text, tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min::text, amount_max::text,
	charge_bearer, fee_method, max_fee::text, to_char(effective_from, 'YYYY-MM-DD'), to_char(effective_to, 'YYYY-MM-DD'), evidence_ref, contract_ref,
	covered_fee_types, reason, status, proposed_by, decided_by, decided_at, decision_note, revoked_by, revoked_at, revoke_reason, created_at`

func scanFeePolicy(row pgx.Row, p *domain.FeePolicy) error {
	var min, max, fee string
	if err := row.Scan(&p.PolicyID, &p.TenantID, &p.LegalEntityID, &p.SourceBankID, &p.CurrencyCode, &p.FeeCurrency, &min, &max,
		&p.ChargeBearer, &p.FeeMethod, &fee, &p.EffectiveFrom, &p.EffectiveTo, &p.EvidenceRef, &p.ContractRef,
		&p.CoveredFeeTypes, &p.Reason, &p.Status, &p.ProposedBy, &p.DecidedBy, &p.DecidedAt, &p.DecisionNote, &p.RevokedBy, &p.RevokedAt, &p.RevokeReason, &p.CreatedAt); err != nil {
		return err
	}
	var err error
	for dst, src := range map[*domain.Decimal]string{&p.AmountMin: min, &p.AmountMax: max, &p.MaxFee: fee} {
		if *dst, err = nullableDecimal(&src); err != nil {
			return err
		}
	}
	return nil
}

// resolveFeePolicy finds, and locks against a concurrent revocation, the one ACTIVE policy covering the transfer today:
// its paying entity and bank, currency, charge bearer, amount band and window. None is ErrFeePolicyMissing (the fee is
// not bounded: blocked, Q6); several is ErrFeePolicyAmbiguous (none is chosen).
func resolveFeePolicy(ctx context.Context, tx pgx.Tx, t *domain.TreasuryTransfer) (*domain.FeePolicy, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+feePolicyColumns+` FROM transfer_fee_policies p
		WHERE p.tenant_id = $1 AND p.status = 'ACTIVE' AND p.currency_code = $3 AND p.charge_bearer = $4
		  AND p.amount_min <= $5::numeric AND p.amount_max >= $5::numeric
		  AND p.effective_from <= (now() AT TIME ZONE 'UTC')::date AND p.effective_to >= (now() AT TIME ZONE 'UTC')::date
		  AND (p.legal_entity_id, p.source_bank_id) = (SELECT a.legal_entity_id, a.bank_identifier FROM bank_accounts a WHERE a.tenant_id = $1 AND a.bank_account_id::text = $2)
		ORDER BY p.created_at
		FOR SHARE OF p`, t.TenantID, t.SourceBankAccountID, t.CurrencyCode, t.ChargeBearer, string(t.Amount))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []domain.FeePolicy
	for rows.Next() {
		var p domain.FeePolicy
		if err := scanFeePolicy(rows, &p); err != nil {
			return nil, err
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, domain.ErrFeePolicyMissing
	case 1:
		return &found[0], nil
	}
	return nil, domain.ErrFeePolicyAmbiguous
}

// TransferFeePolicyValid reports whether the fee policy a transfer was approved under is still ACTIVE and in its window
// at now (Q5: resolved again at release).
func (s *PgStore) TransferFeePolicyValid(ctx context.Context, tenantID, policyID string, now time.Time) (bool, error) {
	if policyID == "" {
		return false, nil
	}
	var n int
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM transfer_fee_policies WHERE tenant_id = $1 AND policy_id::text = $2 AND status = 'ACTIVE'
			AND effective_from <= $3::date AND effective_to >= $3::date`, tenantID, policyID, now.UTC().Format(time.DateOnly)).Scan(&n)
	})
	return n == 1, err
}

// ProposeFeePolicy proposes a fee policy or certified zero-fee route; idempotent on the request key.
func (s *PgStore) ProposeFeePolicy(ctx context.Context, p domain.ProposeFeePolicyParams) (*domain.FeePolicy, bool, error) {
	var out domain.FeePolicy
	created := false
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		err := scanFeePolicy(tx.QueryRow(ctx, `SELECT `+feePolicyColumns+` FROM transfer_fee_policies p WHERE tenant_id = $1 AND request_key = $2`, p.TenantID, p.RequestKey), &out)
		if err == nil {
			if out.LegalEntityID != p.LegalEntityID || out.SourceBankID != p.SourceBankID || out.ChargeBearer != p.ChargeBearer || out.FeeMethod != p.FeeMethod ||
				out.MaxFee != p.MaxFee || out.AmountMin != p.AmountMin || out.AmountMax != p.AmountMax || out.CurrencyCode != p.CurrencyCode ||
				out.EffectiveFrom != p.EffectiveFrom || out.EffectiveTo != p.EffectiveTo {
				return fmt.Errorf("%w: the Idempotency-Key was used for another proposal", domain.ErrFeePolicyInvalid)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := scanFeePolicy(tx.QueryRow(ctx, `
			INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max,
				charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, covered_fee_types, reason, request_key, proposed_by)
			VALUES ($1,$2,$3,$4,$5,$6::numeric,$7::numeric,$8,$9,$10::numeric,$11::date,$12::date,$13,$14,$15,$16,$17,$18)
			RETURNING `+feePolicyColumns,
			p.TenantID, p.LegalEntityID, p.SourceBankID, p.CurrencyCode, p.FeeCurrency, string(p.AmountMin), string(p.AmountMax),
			p.ChargeBearer, p.FeeMethod, string(p.MaxFee), p.EffectiveFrom, p.EffectiveTo, p.EvidenceRef, p.ContractRef, p.CoveredFeeTypes, p.Reason,
			p.RequestKey, p.ProposedBy), &out); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return nil, false, feePolicyStoreErr(err)
	}
	return &out, created, nil
}

// DecideFeePolicy approves or rejects a pending policy, by someone other than its proposer. Approving is refused while
// another ACTIVE policy covers any of the same scope, amount band and window: one policy decides a transfer's fee.
func (s *PgStore) DecideFeePolicy(ctx context.Context, p domain.DecideFeePolicyParams) (*domain.FeePolicy, error) {
	var out domain.FeePolicy
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		err := scanFeePolicy(tx.QueryRow(ctx, `SELECT `+feePolicyColumns+` FROM transfer_fee_policies p WHERE tenant_id = $1 AND policy_id::text = $2 FOR UPDATE`, p.TenantID, p.PolicyID), &out)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrFeePolicyNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case out.Status != domain.FeePolicyPending:
			return domain.ErrFeePolicyNotPending
		case out.ProposedBy == p.DeciderID:
			return domain.ErrFeePolicySelfApproval
		}
		status := domain.FeePolicyRejected
		if p.Approve {
			status = domain.FeePolicyActive
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('fee-policy:' || $1::text || ':' || $2::text || ':' || $3::text))`, p.TenantID, out.LegalEntityID, out.SourceBankID); err != nil {
				return err
			}
			var overlapping int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM transfer_fee_policies WHERE tenant_id = $1 AND status = 'ACTIVE' AND policy_id::text <> $2
				AND legal_entity_id = $3 AND source_bank_id = $4 AND currency_code = $5 AND charge_bearer = $6
				AND amount_min <= $8::numeric AND amount_max >= $7::numeric
				AND effective_from <= $10::date AND effective_to >= $9::date`,
				p.TenantID, p.PolicyID, out.LegalEntityID, out.SourceBankID, out.CurrencyCode, out.ChargeBearer,
				string(out.AmountMin), string(out.AmountMax), out.EffectiveFrom, out.EffectiveTo).Scan(&overlapping); err != nil {
				return err
			}
			if overlapping > 0 {
				return domain.ErrFeePolicyOverlap
			}
		}
		return scanFeePolicy(tx.QueryRow(ctx, `UPDATE transfer_fee_policies SET status = $3, decided_by = $4, decided_at = now(), decision_note = $5
			WHERE tenant_id = $1 AND policy_id::text = $2 AND status = 'PENDING_APPROVAL' RETURNING `+feePolicyColumns, p.TenantID, p.PolicyID, status, p.DeciderID, p.Note), &out)
	})
	if err != nil {
		return nil, feePolicyStoreErr(err)
	}
	return &out, nil
}

// RevokeFeePolicy ends an active policy: transfers approved under it can no longer be released.
func (s *PgStore) RevokeFeePolicy(ctx context.Context, p domain.RevokeFeePolicyParams) (*domain.FeePolicy, error) {
	var out domain.FeePolicy
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		return scanFeePolicy(tx.QueryRow(ctx, `UPDATE transfer_fee_policies SET status = 'REVOKED', revoked_by = $3, revoked_at = now(), revoke_reason = $4
			WHERE tenant_id = $1 AND policy_id::text = $2 AND status = 'ACTIVE' RETURNING `+feePolicyColumns, p.TenantID, p.PolicyID, p.RevokedBy, p.Reason), &out)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.GetFeePolicy(ctx, p.TenantID, p.PolicyID); gerr != nil {
			return nil, gerr
		}
		return nil, domain.ErrFeePolicyNotRevocable
	}
	if err != nil {
		return nil, feePolicyStoreErr(err)
	}
	return &out, nil
}

// GetFeePolicy reads one policy.
func (s *PgStore) GetFeePolicy(ctx context.Context, tenantID, id string) (*domain.FeePolicy, error) {
	var out domain.FeePolicy
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanFeePolicy(tx.QueryRow(ctx, `SELECT `+feePolicyColumns+` FROM transfer_fee_policies p WHERE tenant_id = $1 AND policy_id::text = $2`, tenantID, id), &out)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFeePolicyNotFound
	}
	if err != nil {
		return nil, feePolicyStoreErr(err)
	}
	return &out, nil
}

// ListFeePolicies is a legal entity's policies, newest first.
func (s *PgStore) ListFeePolicies(ctx context.Context, tenantID, legalEntityID string) ([]domain.FeePolicy, error) {
	out := []domain.FeePolicy{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+feePolicyColumns+` FROM transfer_fee_policies p WHERE tenant_id = $1 AND legal_entity_id = $2 ORDER BY created_at DESC, policy_id`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p domain.FeePolicy
			if err := scanFeePolicy(rows, &p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, feePolicyStoreErr(err)
	}
	return out, nil
}

func feePolicyStoreErr(err error) error {
	for _, sentinel := range []error{domain.ErrFeePolicyNotFound, domain.ErrFeePolicyNotPending, domain.ErrFeePolicyNotRevocable, domain.ErrFeePolicySelfApproval,
		domain.ErrFeePolicyOverlap, domain.ErrFeePolicyInvalid, domain.ErrFeePolicyMissing, domain.ErrFeePolicyAmbiguous} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}

// feeArg is a fee-basis value for the approval UPDATE, or "" (NULL) when the transfer is not pending approval.
func feeArg(ok bool, v func() string) string {
	if !ok {
		return ""
	}
	return v()
}
