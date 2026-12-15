package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// finalStatusSQL lists the statuses after which no lifecycle command applies.
const finalStatusSQL = `('TERMINATED','EXPIRED','ARCHIVED')`

// escapeLike makes a user string safe inside an ILIKE pattern.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// contractWhere builds the WHERE body (without the keyword) for a contract
// filter, with the tenant predicate always first. Every user value is a bound
// parameter. The table must be aliased "c".
func contractWhere(f domain.ContractFilter, tenantID string) (string, []any) {
	args := []any{tenantID}
	next := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{"c.tenant_id = $1"}

	if f.LegalEntityID != "" {
		conds = append(conds, "c.legal_entity_id = "+next(f.LegalEntityID))
	}
	if len(f.Statuses) > 0 {
		vals := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			vals[i] = string(st)
		}
		conds = append(conds, "c.status = ANY("+next(vals)+"::text[])")
	}
	if len(f.SignatureStatus) > 0 {
		vals := make([]string, len(f.SignatureStatus))
		for i, st := range f.SignatureStatus {
			vals[i] = string(st)
		}
		conds = append(conds, "c.signature_status = ANY("+next(vals)+"::text[])")
	}
	if f.ContractType != "" {
		conds = append(conds, "c.contract_type = "+next(string(f.ContractType)))
	}
	if f.Jurisdiction != "" {
		conds = append(conds, "c.jurisdiction = "+next(f.Jurisdiction))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		p := next("%" + escapeLike(q) + "%")
		conds = append(conds, "(c.title ILIKE "+p+" OR c.counterparty_name ILIKE "+p+")")
	}
	if f.RenewalWithinDays > 0 {
		now := f.Now
		if now.IsZero() {
			now = time.Now()
		}
		from := now.UTC().Format("2006-01-02")
		to := now.UTC().AddDate(0, 0, f.RenewalWithinDays).Format("2006-01-02")
		conds = append(conds,
			"c.effective_to IS NOT NULL",
			"c.effective_to >= "+next(from)+"::date",
			"c.effective_to <= "+next(to)+"::date",
			"c.status NOT IN "+finalStatusSQL)
	}
	if f.HasOpenDeviations {
		conds = append(conds, `EXISTS (SELECT 1 FROM contract_deviations d
			WHERE d.tenant_id = c.tenant_id AND d.contract_id = c.contract_id
			  AND d.status IN ('OPEN','REJECTED'))`)
	}
	return strings.Join(conds, " AND "), args
}

// SummarizeContracts computes the KPI aggregate in one read transaction.
func (s *PgStore) SummarizeContracts(ctx context.Context, legalEntityID string, renewalWindowDays int, now time.Time) (*domain.ContractSummary, error) {
	if renewalWindowDays <= 0 {
		renewalWindowDays = domain.DefaultRenewalWindowDays
	}
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	tenantID := middleware.GetTenantID(ctx)
	today := now.UTC().Format("2006-01-02")
	horizon := now.UTC().AddDate(0, 0, renewalWindowDays).Format("2006-01-02")

	out := &domain.ContractSummary{
		ByStatus:          map[domain.ContractStatus]int{},
		BySignatureStatus: map[domain.SignatureStatus]int{},
		RenewalWindowDays: renewalWindowDays,
		AsOf:              now.UTC(),
	}

	rows, err := tx.Query(ctx, `
		SELECT status, signature_status, COUNT(*)
		FROM contracts
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2)
		GROUP BY status, signature_status`, tenantID, legalEntityID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var st, sig string
		var n int
		if err := rows.Scan(&st, &sig, &n); err != nil {
			rows.Close()
			return nil, err
		}
		out.Total += n
		out.ByStatus[domain.ContractStatus(st)] += n
		out.BySignatureStatus[domain.SignatureStatus(sig)] += n
		if st == string(domain.ContractStatusReview) {
			out.AwaitingReview += n
		}
		// A signature is pending once it has been sent and not yet resolved,
		// on a contract that is still live.
		if (sig == string(domain.SignatureStatusSent) || sig == string(domain.SignatureStatusPartiallySigned)) &&
			!domain.ContractStatus(st).IsFinal() {
			out.PendingSignatures += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := tx.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE effective_to IS NOT NULL
		                   AND effective_to >= $3::date AND effective_to <= $4::date),
		  COUNT(*) FILTER (WHERE effective_to IS NOT NULL AND effective_to < $3::date)
		FROM contracts
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2)
		  AND status NOT IN `+finalStatusSQL,
		tenantID, legalEntityID, today, horizon,
	).Scan(&out.RenewalsDue, &out.ExpiredNotMarked); err != nil {
		return nil, err
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(DISTINCT d.contract_id)
		FROM contract_deviations d
		JOIN contracts c ON c.contract_id = d.contract_id AND c.tenant_id = d.tenant_id
		WHERE d.tenant_id = $1 AND ($2 = '' OR c.legal_entity_id = $2)
		  AND d.status IN ('OPEN','REJECTED')`,
		tenantID, legalEntityID,
	).Scan(&out.WithOpenDeviations); err != nil {
		return nil, err
	}

	_ = tx.Commit(ctx)
	return out, nil
}
