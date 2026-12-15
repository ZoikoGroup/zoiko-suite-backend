package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/payroll-run-svc/internal/domain"
	svcmiddleware "zoiko.io/payroll-run-svc/internal/middleware"
)

type PgStore struct {
	pool *pgxpool.Pool

	// requiredRunApprovals is how many independent signers a run's current calculation
	// snapshot needs before it can be finalized (PAYROLL_RUN_REQUIRED_APPROVALS). Zero
	// disables the check, which only tests that predate run approval use.
	requiredRunApprovals int

	// reconTolerance is the approved absolute tolerance for reconciliation amounts (owner
	// decision D03). Nil is an exact comparison.
	reconTolerance *big.Rat

	// schema is applied as a transaction-local search_path on every withRLS
	// transaction. Empty means the server default, which is what a
	// database-per-service deployment wants.
	//
	// It is set per transaction rather than once per connection because neither
	// connection-level mechanism survives a transaction pooler:
	//
	//   - The DSN's " search_path=x" is a startup option, and Supavisor in
	//     transaction mode drops startup options - a pooled server connection
	//     is shared, so it cannot carry per-client session state.
	//   - ALTER ROLE ... SET search_path is applied by Postgres at SESSION
	//     start, and the pooler reuses server connections whose sessions began
	//     before the change. Measured: of four roles altered at the same
	//     moment, one picked it up and three were still on "$user", public
	//     five minutes and many connections later, with no way to force a
	//     recycle from the client.
	//
	// A transaction-local set_config is re-applied every transaction, so it
	// holds whichever pooled connection serves it.
	schema string
}

func New(pool *pgxpool.Pool, schema string) *PgStore {
	return &PgStore{pool: pool, schema: schema}
}

func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Before anything reads a table: an unqualified name resolves against
	// search_path, and the pooler cannot be relied on to have carried it.
	if s.schema != "" {
		if _, err := tx.Exec(ctx, "SELECT set_config('search_path', $1, true)", s.schema); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// CreatePayrollRun inserts a payroll run in INITIATED status.
//
// Idempotent on (tenant_id, correlation_id): a retried call (e.g. a client
// timeout on a POST that actually succeeded server-side) hits the partial
// unique index added in 000002 and resolves to the ORIGINAL run —
// mutating *r in place to reflect it — rather than creating a duplicate
// payroll run for the same period.
func (s *PgStore) CreatePayrollRun(ctx context.Context, r *domain.PayrollRun) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}

	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO payroll_runs (
				run_id, tenant_id, legal_entity_id, run_number, pay_period_start,
				pay_period_end, pay_date, status, is_shadow_run, total_gross_pay,
				total_net_pay, total_tax_deductions, total_other_deductions, employee_count,
				correlation_id, created_at, updated_at,
				total_employer_contributions, total_employee_contributions, total_tds,
				total_pf, total_esi, total_pt, batch_id, processed_by,
				jurisdiction_code, payment_currency, country_pack_version, country_pack_effective_date, payer_account_ref
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17,
				$18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)
			ON CONFLICT (tenant_id, correlation_id) WHERE correlation_id != '' DO NOTHING
		`, r.RunID, tenantID, r.LegalEntityID, r.RunNumber, r.PayPeriodStart,
			r.PayPeriodEnd, r.PayDate, r.Status, r.IsShadowRun, r.TotalGrossPay,
			r.TotalNetPay, r.TotalTaxDeductions, r.TotalOtherDeductions, r.EmployeeCount,
			r.CorrelationID, r.CreatedAt, r.UpdatedAt,
			r.TotalEmployerContributions, r.TotalEmployeeContributions, r.TotalTDS,
			r.TotalPF, r.TotalESI, r.TotalPT, r.BatchID, r.ProcessedBy,
			r.JurisdictionCode, r.PaymentCurrency, r.CountryPackVersion, r.CountryPackEffectiveDate, r.PayerAccountRef)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			row := tx.QueryRow(ctx, `
				SELECT run_id, run_number, pay_period_start::text, pay_period_end::text, pay_date::text,
				       status, is_shadow_run, total_gross_pay, total_net_pay, total_tax_deductions,
				       total_other_deductions, employee_count, created_at, updated_at, finalized_at,
				       governance_decision_id, snapshot_hash,
				       total_employer_contributions, total_employee_contributions, total_tds,
				       total_pf, total_esi, total_pt, batch_id, processed_by,
				       approved_by, approved_at,
				       jurisdiction_code, payment_currency, country_pack_version,
				       country_pack_effective_date::text, payer_account_ref
				FROM payroll_runs WHERE tenant_id = $1 AND correlation_id = $2
			`, tenantID, r.CorrelationID)
			if err := row.Scan(
				&r.RunID, &r.RunNumber, &r.PayPeriodStart, &r.PayPeriodEnd, &r.PayDate,
				&r.Status, &r.IsShadowRun, &r.TotalGrossPay, &r.TotalNetPay, &r.TotalTaxDeductions,
				&r.TotalOtherDeductions, &r.EmployeeCount, &r.CreatedAt, &r.UpdatedAt, &r.FinalizedAt,
				&r.GovernanceDecisionID, &r.SnapshotHash,
				&r.TotalEmployerContributions, &r.TotalEmployeeContributions, &r.TotalTDS,
				&r.TotalPF, &r.TotalESI, &r.TotalPT, &r.BatchID, &r.ProcessedBy,
				&r.ApprovedBy, &r.ApprovedAt,
				&r.JurisdictionCode, &r.PaymentCurrency, &r.CountryPackVersion, &r.CountryPackEffectiveDate, &r.PayerAccountRef,
			); err != nil {
				return err
			}
			created = false
			return nil
		}
		created = true
		if actor := ActorFromContext(ctx); actor != "" {
			if _, err := tx.Exec(ctx, `UPDATE payroll_runs SET initiated_by = $1 WHERE run_id = $2 AND tenant_id = $3`,
				actor, r.RunID, tenantID); err != nil {
				return err
			}
		}
		return enqueueRunEvent(ctx, tx, tenantID, r.RunID)
	})
	return created, err
}

func (s *PgStore) GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var r domain.PayrollRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT run_id, tenant_id, legal_entity_id, run_number, pay_period_start::text,
			       pay_period_end::text, pay_date::text, status, is_shadow_run, total_gross_pay,
			       total_net_pay, total_tax_deductions, total_other_deductions, employee_count,
			       created_at, updated_at, finalized_at, governance_decision_id, snapshot_hash,
			       total_employer_contributions, total_employee_contributions, total_tds,
			       total_pf, total_esi, total_pt, batch_id, processed_by,
			       approved_by, approved_at,
			       jurisdiction_code, payment_currency, country_pack_version,
			       country_pack_effective_date::text, payer_account_ref
			FROM payroll_runs
			WHERE run_id = $1 AND tenant_id = $2
		`, id, tenantID).Scan(
			&r.RunID, &r.TenantID, &r.LegalEntityID, &r.RunNumber, &r.PayPeriodStart,
			&r.PayPeriodEnd, &r.PayDate, &r.Status, &r.IsShadowRun, &r.TotalGrossPay,
			&r.TotalNetPay, &r.TotalTaxDeductions, &r.TotalOtherDeductions, &r.EmployeeCount,
			&r.CreatedAt, &r.UpdatedAt, &r.FinalizedAt, &r.GovernanceDecisionID, &r.SnapshotHash,
			&r.TotalEmployerContributions, &r.TotalEmployeeContributions, &r.TotalTDS,
			&r.TotalPF, &r.TotalESI, &r.TotalPT, &r.BatchID, &r.ProcessedBy,
			&r.ApprovedBy, &r.ApprovedAt,
			&r.JurisdictionCode, &r.PaymentCurrency, &r.CountryPackVersion, &r.CountryPackEffectiveDate, &r.PayerAccountRef,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPayrollRunNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *PgStore) ListPayrollRuns(ctx context.Context, legalEntityID, status string, isShadowRun *bool) ([]domain.PayrollRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.PayrollRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		query := `
			SELECT run_id, tenant_id, legal_entity_id, run_number, pay_period_start::text,
			       pay_period_end::text, pay_date::text, status, is_shadow_run, total_gross_pay,
			       total_net_pay, total_tax_deductions, total_other_deductions, employee_count,
			       created_at, updated_at, finalized_at, governance_decision_id, snapshot_hash,
			       total_employer_contributions, total_employee_contributions, total_tds,
			       total_pf, total_esi, total_pt, batch_id, processed_by,
			       approved_by, approved_at,
			       jurisdiction_code, payment_currency, country_pack_version,
			       country_pack_effective_date::text, payer_account_ref
			FROM payroll_runs
			WHERE tenant_id = $1
		`
		args := []any{tenantID}

		if legalEntityID != "" {
			args = append(args, legalEntityID)
			query += fmt.Sprintf(" AND legal_entity_id = $%d", len(args))
		}
		if status != "" {
			args = append(args, status)
			query += fmt.Sprintf(" AND status = $%d", len(args))
		}
		if isShadowRun != nil {
			args = append(args, *isShadowRun)
			query += fmt.Sprintf(" AND is_shadow_run = $%d", len(args))
		}
		query += " ORDER BY created_at DESC"

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r domain.PayrollRun
			if err := rows.Scan(
				&r.RunID, &r.TenantID, &r.LegalEntityID, &r.RunNumber, &r.PayPeriodStart,
				&r.PayPeriodEnd, &r.PayDate, &r.Status, &r.IsShadowRun, &r.TotalGrossPay,
				&r.TotalNetPay, &r.TotalTaxDeductions, &r.TotalOtherDeductions, &r.EmployeeCount,
				&r.CreatedAt, &r.UpdatedAt, &r.FinalizedAt, &r.GovernanceDecisionID, &r.SnapshotHash,
				&r.TotalEmployerContributions, &r.TotalEmployeeContributions, &r.TotalTDS,
				&r.TotalPF, &r.TotalESI, &r.TotalPT, &r.BatchID, &r.ProcessedBy,
				&r.ApprovedBy, &r.ApprovedAt,
				&r.JurisdictionCode, &r.PaymentCurrency, &r.CountryPackVersion, &r.CountryPackEffectiveDate, &r.PayerAccountRef,
			); err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) SaveCalculatedResults(ctx context.Context, runID string, totalGross, totalNet, totalTax, totalDeductions float64, slips []domain.PaySlip, shadowComps []domain.ShadowComparison) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// 1. Check run status (must not be COMPLETED)
		var status string
		var calcVersion int
		var currency *string
		err := tx.QueryRow(ctx, "SELECT status, calculation_version, payment_currency FROM payroll_runs WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE",
			runID, tenantID).Scan(&status, &calcVersion, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrPayrollRunNotFound
		}
		if err != nil {
			return err
		}
		if status == "COMPLETED" {
			return domain.ErrRunAlreadyFinalized
		}

		// 2. Clear old calculated slips/shadow comparisons for this run
		if _, err := tx.Exec(ctx, "DELETE FROM pay_slips WHERE run_id = $1 AND tenant_id = $2", runID, tenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM shadow_payroll_comparisons WHERE run_id = $1 AND tenant_id = $2", runID, tenantID); err != nil {
			return err
		}

		// 3. Insert payslips, and the lines behind each one.
		//
		// pay_slip_items cascades on slip_id, so the DELETE above already
		// cleared the previous calculation's lines.
		for _, slip := range slips {
			_, err := tx.Exec(ctx, `
				INSERT INTO pay_slips (
					slip_id, tenant_id, run_id, employee_id, employee_number,
					employee_name, gross_pay, tax_withheld, benefits_deductions,
					net_pay, currency, effective_date, taxable_amount, structure_id, created_at,
					basic_salary, hra, special_allowance, conveyance, medical_allowance, lta,
					pf_employee, pf_employer, esi_employee, esi_employer, pt, tds,
					other_deductions, arrears, bonus, overtime_pay, leave_encashment,
					reimbursements, advance_deduction, loan_deduction
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
					$16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29,
					$30, $31, $32, $33, $34, $35)
			`, slip.SlipID, tenantID, runID, slip.EmployeeID, slip.EmployeeNumber,
				slip.EmployeeName, slip.GrossPay, slip.TaxWithheld, slip.BenefitsDeductions,
				slip.NetPay, slip.Currency, slip.EffectiveDate, slip.TaxableAmount,
				slip.StructureID, slip.CreatedAt,
				slip.BasicSalary, slip.HRA, slip.SpecialAllowance, slip.Conveyance, slip.MedicalAllowance, slip.LTA,
				slip.PFEmployee, slip.PFEmployer, slip.ESIEmployee, slip.ESIEmployer, slip.PT, slip.TDS,
				slip.OtherDeductions, slip.Arrears, slip.Bonus, slip.OvertimePay, slip.LeaveEncashment,
				slip.Reimbursements, slip.AdvanceDeduction, slip.LoanDeduction)
			if err != nil {
				return err
			}

			for _, item := range slip.Items {
				if _, err := tx.Exec(ctx, `
					INSERT INTO pay_slip_items (
						item_id, tenant_id, slip_id, component_id, component_code,
						component_name, component_type, is_taxable, calculation_method,
						calculation_value, amount, sequence, created_at
					) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
				`, item.ItemID, tenantID, slip.SlipID, item.ComponentID, item.ComponentCode,
					item.ComponentName, item.ComponentType, item.IsTaxable, item.CalculationMethod,
					item.CalculationValue, item.Amount, item.Sequence, item.CreatedAt); err != nil {
					return err
				}
			}
			if err := insertTaxLinesTx(ctx, tx, tenantID, slip); err != nil {
				return err
			}
		}

		// 4. Insert shadow comparisons
		for _, comp := range shadowComps {
			_, err := tx.Exec(ctx, `
				INSERT INTO shadow_payroll_comparisons (
					comparison_id, tenant_id, run_id, employee_id, legacy_gross_pay,
					legacy_net_pay, legacy_tax_withheld, zoiko_gross_pay, zoiko_net_pay,
					zoiko_tax_withheld, gross_variance, net_variance, tax_variance,
					is_equivalent, created_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			`, comp.ComparisonID, tenantID, runID, comp.EmployeeID, comp.LegacyGrossPay,
				comp.LegacyNetPay, comp.LegacyTaxWithheld, comp.ZoikoGrossPay, comp.ZoikoNetPay,
				comp.ZoikoTaxWithheld, comp.GrossVariance, comp.NetVariance, comp.TaxVariance,
				comp.IsEquivalent, comp.CreatedAt)
			if err != nil {
				return err
			}
		}

		// 5. Update run summary totals and the calculation snapshot. Every calculation is a
		// new snapshot (version + 1, hash of the totals and every slip), which voids any
		// signature collected on the previous one.
		digest := make([]domain.SlipDigestInput, 0, len(slips))
		for _, sl := range slips {
			digest = append(digest, domain.SlipDigestInput{EmployeeID: sl.EmployeeID, Gross: sl.GrossPay, Tax: sl.TaxWithheld,
				Deductions: sl.BenefitsDeductions, Net: sl.NetPay, Currency: sl.Currency})
		}
		cur := ""
		if currency != nil {
			cur = *currency
		}
		nextVersion := calcVersion + 1
		calcHash := domain.CalculationHash(runID, nextVersion, cur, totalGross, totalNet, totalTax, totalDeductions, len(slips), digest)
		var calculatedBy *string
		if actor := ActorFromContext(ctx); actor != "" {
			calculatedBy = &actor
		}
		_, err = tx.Exec(ctx, `
			UPDATE payroll_runs
			SET status = 'CALCULATED',
			    total_gross_pay = $1,
			    total_net_pay = $2,
			    total_tax_deductions = $3,
			    total_other_deductions = $4,
			    employee_count = $5,
			    updated_at = $6,
			    calculation_version = $9,
			    calculation_hash = $10,
			    processed_by = COALESCE($11, processed_by)
			WHERE run_id = $7 AND tenant_id = $8
		`, totalGross, totalNet, totalTax, totalDeductions, len(slips), time.Now().UTC(), runID, tenantID, nextVersion, calcHash, calculatedBy)
		if err != nil {
			return err
		}
		return enqueueRunEvent(ctx, tx, tenantID, runID)
	})
}

func (s *PgStore) GetPaySlipsByRun(ctx context.Context, runID string) ([]domain.PaySlip, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.PaySlip
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT slip_id, tenant_id, run_id, employee_id, employee_number,
			       employee_name, gross_pay, tax_withheld, benefits_deductions,
			       net_pay, currency, effective_date::text, taxable_amount,
			       structure_id::text, created_at,
			       basic_salary, hra, special_allowance, conveyance, medical_allowance, lta,
			       pf_employee, pf_employer, esi_employee, esi_employer, pt, tds,
			       other_deductions, arrears, bonus, overtime_pay, leave_encashment,
			       reimbursements, advance_deduction, loan_deduction
			FROM pay_slips
			WHERE run_id = $1 AND tenant_id = $2
			ORDER BY employee_name ASC
		`, runID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var slip domain.PaySlip
			if err := rows.Scan(
				&slip.SlipID, &slip.TenantID, &slip.RunID, &slip.EmployeeID, &slip.EmployeeNumber,
				&slip.EmployeeName, &slip.GrossPay, &slip.TaxWithheld, &slip.BenefitsDeductions,
				&slip.NetPay, &slip.Currency, &slip.EffectiveDate, &slip.TaxableAmount,
				&slip.StructureID, &slip.CreatedAt,
				&slip.BasicSalary, &slip.HRA, &slip.SpecialAllowance, &slip.Conveyance, &slip.MedicalAllowance, &slip.LTA,
				&slip.PFEmployee, &slip.PFEmployer, &slip.ESIEmployee, &slip.ESIEmployer, &slip.PT, &slip.TDS,
				&slip.OtherDeductions, &slip.Arrears, &slip.Bonus, &slip.OvertimePay, &slip.LeaveEncashment,
				&slip.Reimbursements, &slip.AdvanceDeduction, &slip.LoanDeduction,
			); err != nil {
				return err
			}
			out = append(out, slip)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Attach the lines. Done in one query for the whole run rather than one
		// per slip: a monthly run for a large entity would otherwise issue
		// hundreds of round trips to render a single page.
		itemRows, err := tx.Query(ctx, `
			SELECT i.item_id, i.tenant_id, i.slip_id, i.component_id::text, i.component_code,
			       i.component_name, i.component_type, i.is_taxable, i.calculation_method,
			       i.calculation_value, i.amount, i.sequence, i.created_at
			FROM pay_slip_items i
			JOIN pay_slips s ON s.slip_id = i.slip_id
			WHERE s.run_id = $1 AND i.tenant_id = $2
			ORDER BY i.sequence ASC, i.component_code ASC
		`, runID, tenantID)
		if err != nil {
			return err
		}
		defer itemRows.Close()

		bySlip := make(map[string][]domain.PaySlipItem)
		for itemRows.Next() {
			var item domain.PaySlipItem
			if err := itemRows.Scan(
				&item.ItemID, &item.TenantID, &item.SlipID, &item.ComponentID, &item.ComponentCode,
				&item.ComponentName, &item.ComponentType, &item.IsTaxable, &item.CalculationMethod,
				&item.CalculationValue, &item.Amount, &item.Sequence, &item.CreatedAt,
			); err != nil {
				return err
			}
			bySlip[item.SlipID] = append(bySlip[item.SlipID], item)
		}
		if err := itemRows.Err(); err != nil {
			return err
		}

		for i := range out {
			out[i].Items = bySlip[out[i].SlipID]
		}
		if err := attachTaxLinesTx(ctx, tx, tenantID, runID, out); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) GetShadowComparisonsByRun(ctx context.Context, runID string) ([]domain.ShadowComparison, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.ShadowComparison
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT comparison_id, tenant_id, run_id, employee_id, legacy_gross_pay,
			       legacy_net_pay, legacy_tax_withheld, zoiko_gross_pay, zoiko_net_pay,
			       zoiko_tax_withheld, gross_variance, net_variance, tax_variance,
			       is_equivalent, created_at
			FROM shadow_payroll_comparisons
			WHERE run_id = $1 AND tenant_id = $2
			ORDER BY created_at ASC
		`, runID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var comp domain.ShadowComparison
			if err := rows.Scan(
				&comp.ComparisonID, &comp.TenantID, &comp.RunID, &comp.EmployeeID, &comp.LegacyGrossPay,
				&comp.LegacyNetPay, &comp.LegacyTaxWithheld, &comp.ZoikoGrossPay, &comp.ZoikoNetPay,
				&comp.ZoikoTaxWithheld, &comp.GrossVariance, &comp.NetVariance, &comp.TaxVariance,
				&comp.IsEquivalent, &comp.CreatedAt,
			); err != nil {
				return err
			}
			out = append(out, comp)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FinalizePayrollRun transitions a run to COMPLETED and stamps two audit
// facts: governanceDecisionID (nil unless the caller supplied one) and a
// snapshot_hash this service computes itself, over the run's own
// already-locked totals — a reproducibility hash an auditor can recompute
// from the stored numbers, not a caller-supplied claim.
func (s *PgStore) FinalizePayrollRun(ctx context.Context, runID string, governanceDecisionID *string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var status string
		var grossPay, netPay, taxDeductions, otherDeductions float64
		var employeeCount int
		err := tx.QueryRow(ctx, `
			SELECT status, total_gross_pay, total_net_pay, total_tax_deductions, total_other_deductions, employee_count
			FROM payroll_runs WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE
		`, runID, tenantID).Scan(&status, &grossPay, &netPay, &taxDeductions, &otherDeductions, &employeeCount)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrPayrollRunNotFound
		}
		if err != nil {
			return err
		}

		if status == "COMPLETED" {
			return domain.ErrRunAlreadyFinalized
		}
		if status != "CALCULATED" {
			return domain.ErrRunNotCalculated
		}
		if s.requiredRunApprovals > 0 {
			if err := requireRunApprovalsTx(ctx, tx, tenantID, runID, s.requiredRunApprovals); err != nil {
				return err
			}
		}

		now := time.Now().UTC()
		snapshotInput := fmt.Sprintf("%s|%.2f|%.2f|%.2f|%.2f|%d", runID, grossPay, netPay, taxDeductions, otherDeductions, employeeCount)
		sum := sha256.Sum256([]byte(snapshotInput))
		snapshotHash := hex.EncodeToString(sum[:])

		_, err = tx.Exec(ctx, `
			UPDATE payroll_runs
			SET status = 'COMPLETED',
			    updated_at = $1,
			    finalized_at = $2,
			    governance_decision_id = $3,
			    snapshot_hash = $4
			WHERE run_id = $5 AND tenant_id = $6
		`, now, now, governanceDecisionID, snapshotHash, runID, tenantID)
		if err != nil {
			return err
		}
		return enqueueRunEvent(ctx, tx, tenantID, runID)
	})
}
