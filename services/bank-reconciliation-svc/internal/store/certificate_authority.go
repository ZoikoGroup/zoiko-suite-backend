package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17j (CTO directive D1): record the authority and independence a certificate was issued under, in the
// certificate's own transaction. See migration 000038 and domain/authority_evidence.go.

// writeCertificateAuthority revalidates the PDP decision the handler captured (obligations understood, not expired
// at the moment the certificate is written) and stores it with the segregation-of-duties outcome. The SoD test
// itself already ran in evaluateCertification under the same locks; reaching here means it passed.
func writeCertificateAuthority(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun, cert *domain.ReconciliationCertificate, certifier string, preparers []string) error {
	dec, captured := domain.AuthorityDecisionFrom(ctx)
	if captured {
		if err := dec.CheckObligations(); err != nil {
			return err
		}
		// Authority is revalidated at execution: the decision must still be live when the certificate is written.
		if err := dec.CheckLive(time.Now().UTC()); err != nil {
			return err
		}
	}
	obligations, err := json.Marshal(nonNilSlice(dec.Obligations))
	if err != nil {
		return err
	}
	reasons, err := json.Marshal(nonNilSlice(dec.ReasonCodes))
	if err != nil {
		return err
	}
	checked, err := json.Marshal(domain.SortedUnique(preparers))
	if err != nil {
		return err
	}
	var decisionID, basis, policySet *string
	var decidedAt *time.Time
	if captured {
		decisionID, basis, policySet, decidedAt = &dec.DecisionID, &dec.DecisionBasis, &dec.PolicySetVersion, &dec.DecidedAt
	}
	// BR-17h D3.2: the period authorization a governed successor's certification relied on, when there is one.
	var periodRef *string
	if pa, ok := domain.PeriodAuthorizationFrom(ctx); ok {
		periodRef = &pa.Reference
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO certificate_authority_evidence (
			certificate_id, tenant_id, run_id, certifier, run_version, decision_captured,
			decision_id, decision_basis, policy_set_version, obligations, reason_codes,
			decision_expires_at, decided_at, sod_result, preparers_checked, certified_at, period_authorization_ref
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11::jsonb,$12,$13,'PASSED',$14::jsonb,$15,$16)`,
		cert.CertificateID, tenantID, run.RunID, certifier, run.Version, captured,
		decisionID, basis, policySet, string(obligations), string(reasons),
		dec.ExpiresAt, decidedAt, string(checked), cert.CertifiedAt, periodRef)
	return err
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// GetCertificateAuthority returns the authority evidence of a run's certificate.
func (s *PgStore) GetCertificateAuthority(ctx context.Context, tenantID, runID string) (*domain.CertificateAuthorityEvidence, error) {
	var ev domain.CertificateAuthorityEvidence
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var (
			decisionID, basis, policySet *string
			obl, reasons, checked        []byte
			expires, decided             *time.Time
		)
		err := tx.QueryRow(ctx, `
			SELECT certificate_id, run_id, certifier, run_version, decision_captured, decision_id, decision_basis,
			       policy_set_version, obligations, reason_codes, decision_expires_at, decided_at, sod_result,
			       preparers_checked, certified_at, period_authorization_ref
			FROM certificate_authority_evidence WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID).Scan(
			&ev.CertificateID, &ev.RunID, &ev.Certifier, &ev.RunVersion, &ev.DecisionCaptured, &decisionID, &basis,
			&policySet, &obl, &reasons, &expires, &decided, &ev.SoDResult, &checked, &ev.CertifiedAt, &ev.PeriodAuthorizationRef)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCertificateAuthorityNotFound
		}
		if err != nil {
			return err
		}
		if ev.DecisionCaptured {
			d := &domain.AuthorityDecision{DecisionID: *decisionID, ExpiresAt: expires, DecidedAt: *decided}
			if basis != nil {
				d.DecisionBasis = *basis
			}
			if policySet != nil {
				d.PolicySetVersion = *policySet
			}
			if err := json.Unmarshal(obl, &d.Obligations); err != nil {
				return err
			}
			if err := json.Unmarshal(reasons, &d.ReasonCodes); err != nil {
				return err
			}
			ev.Decision = d
		}
		return json.Unmarshal(checked, &ev.PreparersChecked)
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &ev, nil
}
