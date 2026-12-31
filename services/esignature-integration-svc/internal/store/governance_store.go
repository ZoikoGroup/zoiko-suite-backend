package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/middleware"
)

// GovernanceStore is the LEG-08 spec-closure persistence contract: provider
// attempts that bracket every provider call, the digest-bound signer set, signer
// authority, certificate validation, signed-artifact verification and the audit
// trail. It is separate from SignatureOrchestrationStore so that interface and its
// fakes are untouched.
type GovernanceStore interface {
	GetGovernance(ctx context.Context, envelopeID string) (*domain.EnvelopeGovernance, error)

	// BeginAttempt validates the action against the envelope's state and records a
	// PENDING provider attempt BEFORE the provider is called. FinishAttempt records
	// what the provider call produced and moves the envelope accordingly.
	BeginAttempt(ctx context.Context, envelopeID string, action domain.ProviderAttemptAction, principalID string, approval *domain.ApprovalCheck) (*domain.SendPlan, error)
	FinishAttempt(ctx context.Context, plan *domain.SendPlan, res domain.AttemptResult, principalID string) (*domain.SignatureEnvelope, error)
	ResolveUnknown(ctx context.Context, envelopeID string, req *domain.ResolveUnknownRequest, principalID string) (*domain.SignatureEnvelope, *domain.ProviderAttempt, error)

	CheckIntegrity(ctx context.Context, envelopeID, currentDocumentHash, principalID string) (*domain.IntegrityResult, error)
	ValidateAuthority(ctx context.Context, participantID string, req *domain.ValidateAuthorityRequest, principalID string) (*domain.Participant, error)
	// ApplyParticipantOutcome moves the envelope to DECLINED when a signer declined, or
	// to SIGNED when every signer has signed. Returns the new status, or "" for none.
	ApplyParticipantOutcome(ctx context.Context, envelopeID, principalID string) (string, error)

	RecordCertificateValidation(ctx context.Context, envelopeID string, req *domain.RecordCertificateValidationRequest, principalID string) (*domain.CertificateValidation, error)
	GetCertificateValidation(ctx context.Context, envelopeID string) (*domain.CertificateValidationView, error)
	VerifySignedArtifact(ctx context.Context, envelopeID, artifactHash, principalID string) (*domain.ArtifactVerification, error)
	GetSignedArtifact(ctx context.Context, envelopeID string) (*domain.SignedArtifactView, error)

	// ParticipantEnvelope returns the envelope a participant belongs to, for authorization.
	ParticipantEnvelope(ctx context.Context, participantID string) (string, error)
	GetSignerStatus(ctx context.Context, envelopeID string) (*domain.SignerStatusView, error)
	ListAudit(ctx context.Context, envelopeID string) ([]domain.EnvelopeAuditEvent, error)
	Audit(ctx context.Context, envelopeID, eventType, actorID string, detail map[string]interface{}) error
}

type PgGovernanceStore struct {
	pool *pgxpool.Pool
}

func NewPgGovernanceStore(pool *pgxpool.Pool) *PgGovernanceStore {
	return &PgGovernanceStore{pool: pool}
}

func (p *PgGovernanceStore) withTenant(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", middleware.GetTenantID(ctx)); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const govEnvelopeColumns = `envelope_id, tenant_id, legal_entity_id, provider, document_title, signer_email, signer_name,
	status, COALESCE(external_ref,''), created_at, updated_at, COALESCE(contract_id,''), COALESCE(document_vault_id,''), COALESCE(document_hash,''), row_version`

func scanGovEnvelope(row pgx.Row, e *domain.SignatureEnvelope) error {
	return row.Scan(&e.EnvelopeID, &e.TenantID, &e.LegalEntityID, &e.Provider, &e.DocumentTitle, &e.SignerEmail, &e.SignerName,
		&e.Status, &e.ExternalRef, &e.CreatedAt, &e.UpdatedAt, &e.ContractID, &e.DocumentVaultID, &e.DocumentHash, &e.RowVersion)
}

func loadEnvelope(ctx context.Context, tx pgx.Tx, tenantID, id string, forUpdate bool) (*domain.SignatureEnvelope, error) {
	q := `SELECT ` + govEnvelopeColumns + ` FROM signature_envelopes WHERE envelope_id = $1 AND tenant_id = $2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var e domain.SignatureEnvelope
	if err := scanGovEnvelope(tx.QueryRow(ctx, q, id, tenantID), &e); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrEnvelopeNotFound
		}
		return nil, err
	}
	return &e, nil
}

func auditTx(ctx context.Context, tx pgx.Tx, tenantID, envelopeID, eventType, actor string, detail map[string]interface{}) error {
	if detail == nil {
		detail = map[string]interface{}{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO envelope_audit_events (audit_id, tenant_id, envelope_id, event_type, actor_id, detail)
		VALUES ($1, $2, $3, $4, $5, $6)`, uuid.New().String(), tenantID, envelopeID, eventType, actor, b)
	return err
}

func listParticipantsTx(ctx context.Context, tx pgx.Tx, tenantID, envelopeID string) ([]domain.Participant, error) {
	rows, err := tx.Query(ctx, `SELECT `+participantColumns+` FROM participants WHERE envelope_id = $1 AND tenant_id = $2 ORDER BY invited_at, participant_id`,
		envelopeID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Participant{}
	for rows.Next() {
		var pt domain.Participant
		if err := scanParticipant(rows, &pt); err != nil {
			return nil, err
		}
		out = append(out, pt)
	}
	return out, rows.Err()
}

type unknownAttempt struct {
	ID     string
	Action domain.ProviderAttemptAction
}

// unknownAttempts lists the SEND and VOID attempts still UNKNOWN, oldest first.
// CHECK_STATUS is never left UNKNOWN: a refresh that fails is simply FAILED.
func unknownAttempts(ctx context.Context, tx pgx.Tx, tenantID, envelopeID string) ([]unknownAttempt, error) {
	rows, err := tx.Query(ctx, `SELECT attempt_id, attempted_action FROM provider_attempts
		WHERE envelope_id = $1 AND tenant_id = $2 AND outcome = 'UNKNOWN' AND attempted_action IN ('SEND','VOID')
		ORDER BY attempted_at`, envelopeID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []unknownAttempt
	for rows.Next() {
		var u unknownAttempt
		if err := rows.Scan(&u.ID, &u.Action); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func setEnvelopeStatus(ctx context.Context, tx pgx.Tx, envelopeID, status string) error {
	_, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = $2, updated_at = now() WHERE envelope_id = $1`, envelopeID, status)
	return err
}

func isTerminalStatus(s string) bool {
	switch s {
	case domain.EnvelopeSigned, domain.EnvelopeVoided, domain.EnvelopeDeclined, domain.EnvelopeExpired:
		return true
	}
	return false
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ── governance state ─────────────────────────────────────────────────────────

func (p *PgGovernanceStore) GetGovernance(ctx context.Context, envelopeID string) (*domain.EnvelopeGovernance, error) {
	tenantID := middleware.GetTenantID(ctx)
	var g domain.EnvelopeGovernance
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var detail, invReason, voidReason, before, certAction *string
		err := tx.QueryRow(ctx, `
			SELECT e.envelope_id, e.status, COALESCE(e.signer_set_digest,''), e.signer_set_bound_at, e.approval_check, e.approval_detail,
			       e.approved_contract_version, e.invalidated_at, e.invalidation_reason, e.void_reason, e.status_before_unknown,
			       sp.certificate_failure_action,
			       (SELECT count(*) FROM provider_attempts pa WHERE pa.envelope_id = e.envelope_id AND pa.outcome = 'UNKNOWN')
			FROM signature_envelopes e
			LEFT JOIN signature_profiles sp ON sp.profile_id = e.signature_profile_id
			WHERE e.envelope_id = $1 AND e.tenant_id = $2`, envelopeID, tenantID).
			Scan(&g.EnvelopeID, &g.Status, &g.SignerSetDigest, &g.SignerSetBoundAt, &g.ApprovalCheck, &detail,
				&g.ApprovedContractVersion, &g.InvalidatedAt, &invReason, &voidReason, &before, &certAction, &g.UnresolvedUnknownAttempts)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrEnvelopeNotFound
			}
			return err
		}
		g.ApprovalDetail, g.InvalidationReason, g.VoidReason = deref(detail), deref(invReason), deref(voidReason)
		g.StatusBeforeUnknown, g.CertificateFailureAction = deref(before), deref(certAction)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// ── provider attempts bracketing a provider call ─────────────────────────────

func (p *PgGovernanceStore) BeginAttempt(ctx context.Context, envelopeID string, action domain.ProviderAttemptAction, principalID string, approval *domain.ApprovalCheck) (*domain.SendPlan, error) {
	tenantID := middleware.GetTenantID(ctx)
	var plan domain.SendPlan
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, true)
		if err != nil {
			return err
		}
		if err := checkExpectedVersion(ctx, env.RowVersion); err != nil {
			return err
		}
		unknown, err := unknownAttempts(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		plan = domain.SendPlan{Envelope: env, Action: action}

		switch action {
		case domain.AttemptActionSend:
			if env.Status == domain.EnvelopePendingUnknown || len(unknown) > 0 {
				return domain.ErrUnresolvedUnknownOutcome
			}
			if env.Status != domain.EnvelopePending {
				return domain.ErrEnvelopeNotSendable
			}
			parts, err := listParticipantsTx(ctx, tx, tenantID, envelopeID)
			if err != nil {
				return err
			}
			hasWitness, primaryValidated, unvalidated := false, false, false
			for _, pt := range parts {
				if pt.AuthorityStatus == domain.AuthorityRejected {
					return domain.ErrSignerAuthorityRejected
				}
				if pt.Role == domain.RoleSigner {
					if pt.AuthorityStatus != domain.AuthorityValidated {
						unvalidated = true
					} else if strings.EqualFold(strings.TrimSpace(pt.Email), strings.TrimSpace(env.SignerEmail)) {
						primaryValidated = true
					}
				}
				if pt.Role == domain.RoleWitness {
					hasWitness = true
				}
			}
			var witnessRequired bool
			err = tx.QueryRow(ctx, `SELECT COALESCE(sp.witness_required, false) FROM signature_envelopes e
				LEFT JOIN signature_profiles sp ON sp.profile_id = e.signature_profile_id WHERE e.envelope_id = $1`, envelopeID).Scan(&witnessRequired)
			if err != nil {
				return err
			}
			if witnessRequired && !hasWitness {
				return domain.ErrWitnessRequired
			}
			// The primary signer lives on the envelope row, which carries no authority, so they are validated as a
			// participant like everyone else.
			if unvalidated || !primaryValidated {
				return domain.ErrSignerAuthorityNotValidated
			}
			plan.Participants = parts
			plan.SignerSetDigest = domain.SignerSetDigest(env.SignerEmail, parts)
			ap := domain.ApprovalCheck{Status: domain.ApprovalNotChecked, Detail: "no approval check was performed"}
			if approval != nil {
				ap = *approval
			}
			if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET signer_set_digest = $2, signer_set_bound_at = now(),
				approval_check = $3, approval_detail = NULLIF($4,''), approved_contract_version = $5, updated_at = now()
				WHERE envelope_id = $1`, envelopeID, plan.SignerSetDigest, ap.Status, ap.Detail, ap.Version); err != nil {
				return err
			}
		case domain.AttemptActionVoid:
			if env.Status == domain.EnvelopePending {
				plan.LocalOnly = true
				return nil
			}
			if env.Status == domain.EnvelopePendingUnknown || len(unknown) > 0 {
				return domain.ErrUnresolvedUnknownOutcome
			}
			if env.Status != domain.EnvelopeSent && env.Status != domain.EnvelopeDelivered {
				return domain.ErrEnvelopeNotVoidable
			}
		case domain.AttemptActionCheckStatus:
			switch env.Status {
			case domain.EnvelopeSent, domain.EnvelopeDelivered, domain.EnvelopePendingUnknown:
			default:
				return domain.ErrEnvelopeNotRefreshable
			}
			if env.ExternalRef == "" {
				return domain.ErrEnvelopeNotRefreshable
			}
		default:
			return domain.ErrInvalidAttemptAction
		}

		plan.AttemptID = uuid.New().String()
		if _, err := tx.Exec(ctx, `INSERT INTO provider_attempts (attempt_id, tenant_id, envelope_id, idempotency_key, provider, attempted_action, outcome)
			VALUES ($1, $2, $3, $4, $5, $6, 'PENDING')`,
			plan.AttemptID, tenantID, envelopeID, "leg08-"+strings.ToLower(string(action))+"-"+plan.AttemptID, env.Provider, string(action)); err != nil {
			return err
		}
		return auditTx(ctx, tx, tenantID, envelopeID, "ATTEMPT_STARTED", principalID,
			map[string]interface{}{"attempt_id": plan.AttemptID, "action": action, "signer_set_digest": plan.SignerSetDigest})
	})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func statusRank(s string) int {
	switch s {
	case domain.EnvelopeSent:
		return 1
	case domain.EnvelopeDelivered:
		return 2
	case domain.EnvelopeSigned:
		return 3
	}
	return 0
}

func (p *PgGovernanceStore) FinishAttempt(ctx context.Context, plan *domain.SendPlan, res domain.AttemptResult, principalID string) (*domain.SignatureEnvelope, error) {
	tenantID := middleware.GetTenantID(ctx)
	envelopeID := plan.Envelope.EnvelopeID
	var out *domain.SignatureEnvelope
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, true)
		if err != nil {
			return err
		}
		if plan.LocalOnly {
			if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'VOIDED', void_reason = NULLIF($2,''), updated_at = now() WHERE envelope_id = $1`,
				envelopeID, res.Reason); err != nil {
				return err
			}
			if err := auditTx(ctx, tx, tenantID, envelopeID, "ENVELOPE_VOIDED", principalID,
				map[string]interface{}{"reason": res.Reason, "provider_contacted": false}); err != nil {
				return err
			}
			out, err = loadEnvelope(ctx, tx, tenantID, envelopeID, false)
			if err != nil {
				return err
			}
			return emitIntent(ctx, tx, out)
		}
		if res.Outcome == domain.AttemptPending || !res.Outcome.Valid() {
			return domain.ErrInvalidAttemptOutcome
		}
		if _, err := tx.Exec(ctx, `UPDATE provider_attempts SET outcome = $2, provider_response_ref = NULLIF($3,''), error_detail = NULLIF($4,'')
			WHERE attempt_id = $1 AND tenant_id = $5`, plan.AttemptID, string(res.Outcome), res.ExternalRef, res.ErrorDetail, tenantID); err != nil {
			return err
		}

		switch plan.Action {
		case domain.AttemptActionSend:
			switch res.Outcome {
			case domain.AttemptSucceeded:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'SENT', external_ref = $2, updated_at = now() WHERE envelope_id = $1`,
					envelopeID, res.ExternalRef); err != nil {
					return err
				}
			case domain.AttemptFailed:
				// Nothing reached the provider: unbind so the signer set can still change.
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET signer_set_digest = NULL, signer_set_bound_at = NULL, updated_at = now() WHERE envelope_id = $1`,
					envelopeID); err != nil {
					return err
				}
			case domain.AttemptUnknown:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'PENDING_UNKNOWN', status_before_unknown = 'PENDING', updated_at = now() WHERE envelope_id = $1`,
					envelopeID); err != nil {
					return err
				}
			}
		case domain.AttemptActionVoid:
			switch res.Outcome {
			case domain.AttemptSucceeded:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'VOIDED', void_reason = NULLIF($2,''), updated_at = now() WHERE envelope_id = $1`,
					envelopeID, res.Reason); err != nil {
					return err
				}
			case domain.AttemptUnknown:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'PENDING_UNKNOWN', status_before_unknown = $2, updated_at = now() WHERE envelope_id = $1`,
					envelopeID, env.Status); err != nil {
					return err
				}
			}
		case domain.AttemptActionCheckStatus:
			if res.Outcome == domain.AttemptSucceeded {
				if err := applyObservation(ctx, tx, tenantID, env, res, principalID); err != nil {
					return err
				}
			}
		}
		if err := auditTx(ctx, tx, tenantID, envelopeID, "ATTEMPT_FINISHED", principalID, map[string]interface{}{
			"attempt_id": plan.AttemptID, "action": plan.Action, "outcome": res.Outcome, "provider_status": res.ProviderStatus,
		}); err != nil {
			return err
		}
		out, err = loadEnvelope(ctx, tx, tenantID, envelopeID, false)
		if err != nil {
			return err
		}
		return emitIntent(ctx, tx, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// applyObservation applies a provider status refresh: it resolves earlier UNKNOWN
// attempts against what the provider reports, moves the envelope forward only, and
// steps signer progress through the legal participant transitions.
func applyObservation(ctx context.Context, tx pgx.Tx, tenantID string, env *domain.SignatureEnvelope, res domain.AttemptResult, principalID string) error {
	target := strings.ToUpper(res.ProviderStatus)
	switch target {
	case domain.EnvelopeSent, domain.EnvelopeDelivered, domain.EnvelopeSigned, domain.EnvelopeDeclined, domain.EnvelopeExpired, domain.EnvelopeVoided:
	default:
		return fmt.Errorf("%w: %q", domain.ErrUnrecognisedProviderStatus, res.ProviderStatus)
	}

	unknown, err := unknownAttempts(ctx, tx, tenantID, env.EnvelopeID)
	if err != nil {
		return err
	}
	for _, u := range unknown {
		outcome := "SUCCEEDED" // the provider holds the envelope, so the SEND happened
		if u.Action == domain.AttemptActionVoid && target != domain.EnvelopeVoided {
			outcome = "FAILED"
		}
		if _, err := tx.Exec(ctx, `UPDATE provider_attempts SET outcome = $2, resolved_at = now(), resolved_by_principal_id = $3,
			provider_response_ref = COALESCE(provider_response_ref, 'status-refresh') WHERE attempt_id = $1`, u.ID, outcome, principalID); err != nil {
			return err
		}
	}

	switch {
	case isTerminalStatus(env.Status):
		if env.Status != target {
			if err := auditTx(ctx, tx, tenantID, env.EnvelopeID, "PROVIDER_STATUS_CONFLICT", principalID,
				map[string]interface{}{"local_status": env.Status, "provider_status": target}); err != nil {
				return err
			}
		}
	case env.Status == domain.EnvelopePendingUnknown:
		if err := setEnvelopeStatus(ctx, tx, env.EnvelopeID, target); err != nil {
			return err
		}
	case env.Status != target:
		if statusRank(target) > 0 && statusRank(env.Status) >= statusRank(target) {
			break // never regress
		}
		if env.Status == domain.EnvelopeSent && target == domain.EnvelopeSigned {
			if err := setEnvelopeStatus(ctx, tx, env.EnvelopeID, domain.EnvelopeDelivered); err != nil {
				return err
			}
		}
		if err := setEnvelopeStatus(ctx, tx, env.EnvelopeID, target); err != nil {
			return err
		}
	}

	for _, ob := range res.Signers {
		var id, state string
		err := tx.QueryRow(ctx, `SELECT participant_id, participant_state FROM participants
			WHERE envelope_id = $1 AND tenant_id = $2 AND lower(email) = lower($3) FOR UPDATE`, env.EnvelopeID, tenantID, ob.Email).Scan(&id, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		for _, s := range participantSteps(state, strings.ToUpper(ob.State)) {
			col := map[string]string{"VIEWED": "viewed_at", "SIGNED": "signed_at", "DECLINED": "declined_at"}[s]
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE participants SET participant_state = $2, %s = now() WHERE participant_id = $1`, col), id, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// participantSteps returns the legal chain of states from `from` to `to`.
func participantSteps(from, to string) []string {
	if from == "SIGNED" || from == "DECLINED" || from == to {
		return nil
	}
	switch to {
	case "VIEWED":
		if from == "INVITED" {
			return []string{"VIEWED"}
		}
	case "SIGNED":
		if from == "INVITED" {
			return []string{"VIEWED", "SIGNED"}
		}
		return []string{"SIGNED"}
	case "DECLINED":
		return []string{"DECLINED"}
	}
	return nil
}

// ResolveUnknown closes an UNKNOWN SEND/VOID attempt on the ORIGINAL envelope with a
// cited provider reference. It never creates a replacement and never re-sends.
func (p *PgGovernanceStore) ResolveUnknown(ctx context.Context, envelopeID string, req *domain.ResolveUnknownRequest, principalID string) (*domain.SignatureEnvelope, *domain.ProviderAttempt, error) {
	outcome := domain.ProviderAttemptOutcome(strings.ToUpper(req.Outcome))
	if outcome != domain.AttemptSucceeded && outcome != domain.AttemptFailed {
		return nil, nil, domain.ErrReconcileOutcomeMustBeFinal
	}
	if strings.TrimSpace(req.ProviderResponseRef) == "" {
		return nil, nil, domain.ErrEvidenceRefRequired
	}
	tenantID := middleware.GetTenantID(ctx)
	var envOut *domain.SignatureEnvelope
	var attOut domain.ProviderAttempt
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, true)
		if err != nil {
			return err
		}
		if err := checkExpectedVersion(ctx, env.RowVersion); err != nil {
			return err
		}
		unknown, err := unknownAttempts(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		if len(unknown) == 0 {
			return domain.ErrNoUnknownOutcome
		}
		target := unknown[len(unknown)-1]
		if req.AttemptID != "" {
			found := false
			for _, u := range unknown {
				if u.ID == req.AttemptID {
					target, found = u, true
				}
			}
			if !found {
				return domain.ErrAttemptNotUnknown
			}
		}
		if target.Action == domain.AttemptActionSend && outcome == domain.AttemptSucceeded && strings.TrimSpace(req.ExternalRef) == "" && env.ExternalRef == "" {
			return domain.ErrExternalRefRequired
		}
		if err := scanAttempt(tx.QueryRow(ctx, `UPDATE provider_attempts SET outcome = $2, provider_response_ref = $3,
			resolved_at = now(), resolved_by_principal_id = $4 WHERE attempt_id = $1 RETURNING `+attemptColumns,
			target.ID, string(outcome), req.ProviderResponseRef, principalID), &attOut); err != nil {
			return err
		}

		remaining := 0
		for _, u := range unknown {
			if u.ID != target.ID {
				remaining++
			}
		}
		if env.Status == domain.EnvelopePendingUnknown && remaining == 0 {
			switch {
			case target.Action == domain.AttemptActionSend && outcome == domain.AttemptSucceeded:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'SENT', external_ref = COALESCE(NULLIF($2,''), external_ref), updated_at = now() WHERE envelope_id = $1`,
					envelopeID, req.ExternalRef); err != nil {
					return err
				}
			case target.Action == domain.AttemptActionSend:
				if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'PENDING', signer_set_digest = NULL, signer_set_bound_at = NULL, updated_at = now() WHERE envelope_id = $1`,
					envelopeID); err != nil {
					return err
				}
			case outcome == domain.AttemptSucceeded: // VOID went through
				if err := setEnvelopeStatus(ctx, tx, envelopeID, domain.EnvelopeVoided); err != nil {
					return err
				}
			default: // VOID did not happen: back to where it was
				back := domain.EnvelopeSent
				var before *string
				if err := tx.QueryRow(ctx, `SELECT status_before_unknown FROM signature_envelopes WHERE envelope_id = $1`, envelopeID).Scan(&before); err != nil {
					return err
				}
				if deref(before) == domain.EnvelopeDelivered {
					back = domain.EnvelopeDelivered
				}
				if err := setEnvelopeStatus(ctx, tx, envelopeID, back); err != nil {
					return err
				}
			}
		}
		if err := auditTx(ctx, tx, tenantID, envelopeID, "UNKNOWN_OUTCOME_RESOLVED", principalID, map[string]interface{}{
			"attempt_id": target.ID, "action": target.Action, "outcome": outcome, "provider_response_ref": req.ProviderResponseRef,
		}); err != nil {
			return err
		}
		envOut, err = loadEnvelope(ctx, tx, tenantID, envelopeID, false)
		if err != nil {
			return err
		}
		return emitIntent(ctx, tx, &ResolveUnknownResult{Envelope: envOut, Attempt: &attOut})
	})
	if err != nil {
		return nil, nil, err
	}
	return envOut, &attOut, nil
}

// ── integrity: changed document digest or signer set invalidates the envelope ─

func (p *PgGovernanceStore) CheckIntegrity(ctx context.Context, envelopeID, currentDocumentHash, principalID string) (*domain.IntegrityResult, error) {
	tenantID := middleware.GetTenantID(ctx)
	out := &domain.IntegrityResult{EnvelopeID: envelopeID}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, true)
		if err != nil {
			return err
		}
		if err := checkExpectedVersion(ctx, env.RowVersion); err != nil {
			return err
		}
		out.Status = env.Status
		var bound *string
		if err := tx.QueryRow(ctx, `SELECT signer_set_digest FROM signature_envelopes WHERE envelope_id = $1`, envelopeID).Scan(&bound); err != nil {
			return err
		}
		if isTerminalStatus(env.Status) {
			out.Result = "NOT_APPLICABLE"
			return nil
		}
		if bound == nil {
			out.Result = "NOT_BOUND"
			return nil
		}
		parts, err := listParticipantsTx(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		if cur := domain.SignerSetDigest(env.SignerEmail, parts); cur != *bound {
			out.Reasons = append(out.Reasons, "signer set changed after the envelope was bound")
		}
		if currentDocumentHash != "" && env.DocumentHash != "" && currentDocumentHash != env.DocumentHash {
			out.Reasons = append(out.Reasons, "document digest differs from the digest the envelope was bound to")
		}
		if len(out.Reasons) == 0 {
			out.Result = "INTACT"
			return nil
		}
		out.Result = "INVALIDATED"
		out.ProviderVoidRequired = env.ExternalRef != ""
		reason := strings.Join(out.Reasons, "; ")
		if _, err := tx.Exec(ctx, `UPDATE signature_envelopes SET status = 'VOIDED', invalidated_at = now(), invalidation_reason = $2, updated_at = now() WHERE envelope_id = $1`,
			envelopeID, reason); err != nil {
			return err
		}
		out.Status = domain.EnvelopeVoided
		if err := auditTx(ctx, tx, tenantID, envelopeID, "ENVELOPE_INVALIDATED", principalID,
			map[string]interface{}{"reason": reason, "provider_void_required": out.ProviderVoidRequired}); err != nil {
			return err
		}
		return emitIntent(ctx, tx, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ── signer authority ─────────────────────────────────────────────────────────

func (p *PgGovernanceStore) ValidateAuthority(ctx context.Context, participantID string, req *domain.ValidateAuthorityRequest, principalID string) (*domain.Participant, error) {
	outcome := strings.ToUpper(req.Outcome)
	if outcome != domain.AuthorityValidated && outcome != domain.AuthorityRejected {
		return nil, domain.ErrInvalidAuthorityOutcome
	}
	if strings.TrimSpace(req.EvidenceRef) == "" {
		return nil, domain.ErrEvidenceRefRequired
	}
	tenantID := middleware.GetTenantID(ctx)
	var out domain.Participant
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		pt, err := loadParticipantForUpdate(ctx, tx, tenantID, participantID)
		if err != nil {
			return err
		}
		if err := checkExpectedVersion(ctx, pt.RowVersion); err != nil {
			return err
		}
		env, err := loadEnvelope(ctx, tx, tenantID, pt.EnvelopeID, false)
		if err != nil {
			return err
		}
		if isTerminalStatus(env.Status) {
			return domain.ErrEnvelopeNotAmendable
		}
		if pt.AuthorityStatus != domain.AuthorityNotChecked {
			return domain.ErrAuthorityAlreadyDecided
		}
		if pt.AddedByPrincipalID != "" && pt.AddedByPrincipalID == principalID {
			return domain.ErrAuthorityValidatorSameAs
		}
		if err := scanParticipant(tx.QueryRow(ctx, `UPDATE participants SET authority_status = $2, authority_evidence_ref = $3,
			authority_validated_by = $4, authority_validated_at = now() WHERE participant_id = $1 RETURNING `+participantColumns,
			participantID, outcome, req.EvidenceRef, principalID), &out); err != nil {
			return err
		}
		return auditTx(ctx, tx, tenantID, pt.EnvelopeID, "SIGNER_AUTHORITY_"+outcome, principalID,
			map[string]interface{}{"participant_id": participantID, "evidence_ref": req.EvidenceRef})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *PgGovernanceStore) ApplyParticipantOutcome(ctx context.Context, envelopeID, principalID string) (string, error) {
	tenantID := middleware.GetTenantID(ctx)
	changed := ""
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, true)
		if err != nil {
			return err
		}
		if env.Status != domain.EnvelopeSent && env.Status != domain.EnvelopeDelivered {
			return nil
		}
		parts, err := listParticipantsTx(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		signers, signed := 0, 0
		declined := false
		for _, pt := range parts {
			if pt.ParticipantState == domain.ParticipantDeclined && pt.Role != domain.RoleCC {
				declined = true
			}
			if pt.Role == domain.RoleSigner {
				signers++
				if pt.ParticipantState == domain.ParticipantSigned {
					signed++
				}
			}
		}
		switch {
		case declined:
			changed = domain.EnvelopeDeclined
		case signers > 0 && signed == signers:
			changed = domain.EnvelopeSigned
			if env.Status == domain.EnvelopeSent {
				if err := setEnvelopeStatus(ctx, tx, envelopeID, domain.EnvelopeDelivered); err != nil {
					return err
				}
			}
		default:
			return nil
		}
		if err := setEnvelopeStatus(ctx, tx, envelopeID, changed); err != nil {
			return err
		}
		if err := auditTx(ctx, tx, tenantID, envelopeID, "ENVELOPE_"+changed, principalID, map[string]interface{}{"cause": "participant_progress"}); err != nil {
			return err
		}
		return emitIntent(ctx, tx, &ParticipantOutcomeResult{EnvelopeID: envelopeID, LegalEntityID: env.LegalEntityID, Status: changed})
	})
	return changed, err
}

// ── certificate validation ───────────────────────────────────────────────────

func (p *PgGovernanceStore) RecordCertificateValidation(ctx context.Context, envelopeID string, req *domain.RecordCertificateValidationRequest, principalID string) (*domain.CertificateValidation, error) {
	status := strings.ToUpper(req.Status)
	switch status {
	case domain.CertValid, domain.CertExpired, domain.CertRevoked, domain.CertUnknown:
	default:
		return nil, domain.ErrInvalidCertificateStatus
	}
	if strings.TrimSpace(req.EvidenceRef) == "" || strings.TrimSpace(req.CertificateRef) == "" || strings.TrimSpace(req.Source) == "" {
		return nil, domain.ErrEvidenceRefRequired
	}
	tenantID := middleware.GetTenantID(ctx)
	var out domain.CertificateValidation
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		if _, err := loadEnvelope(ctx, tx, tenantID, envelopeID, false); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO certificate_validations (validation_id, tenant_id, envelope_id, status, certificate_ref, valid_from, valid_to, evidence_ref, source, recorded_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			RETURNING validation_id, envelope_id, status, certificate_ref, valid_from, valid_to, evidence_ref, source, recorded_by, recorded_at`,
			uuid.New().String(), tenantID, envelopeID, status, req.CertificateRef, req.ValidFrom, req.ValidTo, req.EvidenceRef, req.Source, principalID).
			Scan(&out.ValidationID, &out.EnvelopeID, &out.Status, &out.CertificateRef, &out.ValidFrom, &out.ValidTo, &out.EvidenceRef, &out.Source, &out.RecordedBy, &out.RecordedAt)
		if err != nil {
			return err
		}
		return auditTx(ctx, tx, tenantID, envelopeID, "CERTIFICATE_VALIDATION_"+status, principalID,
			map[string]interface{}{"certificate_ref": req.CertificateRef, "evidence_ref": req.EvidenceRef, "source": req.Source})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func certificateViewTx(ctx context.Context, tx pgx.Tx, tenantID, envelopeID string) (*domain.CertificateValidationView, error) {
	v := &domain.CertificateValidationView{EnvelopeID: envelopeID, Status: domain.CertNotChecked, Effect: "NONE"}
	var action *string
	if err := tx.QueryRow(ctx, `SELECT sp.certificate_failure_action FROM signature_envelopes e
		LEFT JOIN signature_profiles sp ON sp.profile_id = e.signature_profile_id WHERE e.envelope_id = $1 AND e.tenant_id = $2`,
		envelopeID, tenantID).Scan(&action); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrEnvelopeNotFound
		}
		return nil, err
	}
	v.FailureAction = deref(action)
	var c domain.CertificateValidation
	err := tx.QueryRow(ctx, `SELECT validation_id, envelope_id, status, certificate_ref, valid_from, valid_to, evidence_ref, source, recorded_by, recorded_at
		FROM certificate_validations WHERE envelope_id = $1 AND tenant_id = $2 ORDER BY recorded_at DESC, validation_id DESC LIMIT 1`, envelopeID, tenantID).
		Scan(&c.ValidationID, &c.EnvelopeID, &c.Status, &c.CertificateRef, &c.ValidFrom, &c.ValidTo, &c.EvidenceRef, &c.Source, &c.RecordedBy, &c.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	v.Latest, v.Status = &c, c.Status
	switch c.Status {
	case domain.CertExpired, domain.CertRevoked:
		v.Effect = domain.CertActionReview
		if v.FailureAction == domain.CertActionBlock {
			v.Effect = domain.CertActionBlock
		}
	case domain.CertUnknown:
		v.Effect = domain.CertActionReview
	}
	return v, nil
}

// certificateBlocks reports whether the latest certificate validation is a failure the
// envelope's profile blocks on.
func certificateBlocks(ctx context.Context, tx pgx.Tx, tenantID, envelopeID string) (bool, error) {
	v, err := certificateViewTx(ctx, tx, tenantID, envelopeID)
	if err != nil {
		return false, err
	}
	return v.Effect == domain.CertActionBlock, nil
}

func (p *PgGovernanceStore) GetCertificateValidation(ctx context.Context, envelopeID string) (*domain.CertificateValidationView, error) {
	var v *domain.CertificateValidationView
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		v, err = certificateViewTx(ctx, tx, middleware.GetTenantID(ctx), envelopeID)
		return err
	})
	return v, err
}

// ── signed artifact ──────────────────────────────────────────────────────────

func (p *PgGovernanceStore) VerifySignedArtifact(ctx context.Context, envelopeID, artifactHash, principalID string) (*domain.ArtifactVerification, error) {
	tenantID := middleware.GetTenantID(ctx)
	var out domain.ArtifactVerification
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		if _, err := loadEnvelope(ctx, tx, tenantID, envelopeID, false); err != nil {
			return err
		}
		var sealed string
		if err := tx.QueryRow(ctx, `SELECT completed_artifact_hash FROM completion_evidence WHERE envelope_id = $1 AND tenant_id = $2`,
			envelopeID, tenantID).Scan(&sealed); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNoCompletionEvidence
			}
			return err
		}
		cert, err := certificateViewTx(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		hashResult, outcome := "MISMATCH", domain.VerifyHashMismatch
		if strings.EqualFold(sealed, artifactHash) {
			hashResult, outcome = "MATCH", domain.VerifyVerified
			switch cert.Effect {
			case domain.CertActionBlock:
				outcome = domain.VerifyBlocked
			case domain.CertActionReview:
				outcome = domain.VerifyReviewRequired
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO artifact_verifications (verification_id, tenant_id, envelope_id, supplied_hash, sealed_hash, hash_result, certificate_status, outcome, verified_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			RETURNING verification_id, envelope_id, supplied_hash, sealed_hash, hash_result, certificate_status, outcome, verified_by, verified_at`,
			uuid.New().String(), tenantID, envelopeID, artifactHash, sealed, hashResult, cert.Status, outcome, principalID).
			Scan(&out.VerificationID, &out.EnvelopeID, &out.SuppliedHash, &out.SealedHash, &out.HashResult, &out.CertificateStatus, &out.Outcome, &out.VerifiedBy, &out.VerifiedAt)
		if err != nil {
			return err
		}
		if err := auditTx(ctx, tx, tenantID, envelopeID, "ARTIFACT_VERIFICATION_"+outcome, principalID,
			map[string]interface{}{"verification_id": out.VerificationID, "hash_result": hashResult}); err != nil {
			return err
		}
		return emitIntent(ctx, tx, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *PgGovernanceStore) GetSignedArtifact(ctx context.Context, envelopeID string) (*domain.SignedArtifactView, error) {
	tenantID := middleware.GetTenantID(ctx)
	view := &domain.SignedArtifactView{EnvelopeID: envelopeID}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var ev domain.CompletionEvidence
		if err := scanEvidence(tx.QueryRow(ctx, `SELECT `+evidenceColumns+` FROM completion_evidence WHERE envelope_id = $1 AND tenant_id = $2`,
			envelopeID, tenantID), &ev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				if _, e := loadEnvelope(ctx, tx, tenantID, envelopeID, false); e != nil {
					return e
				}
				return domain.ErrNoCompletionEvidence
			}
			return err
		}
		view.Evidence = &ev
		cert, err := certificateViewTx(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		view.Certificate = cert
		var v domain.ArtifactVerification
		err = tx.QueryRow(ctx, `SELECT verification_id, envelope_id, supplied_hash, sealed_hash, hash_result, certificate_status, outcome, verified_by, verified_at
			FROM artifact_verifications WHERE envelope_id = $1 AND tenant_id = $2 ORDER BY verified_at DESC, verification_id DESC LIMIT 1`, envelopeID, tenantID).
			Scan(&v.VerificationID, &v.EnvelopeID, &v.SuppliedHash, &v.SealedHash, &v.HashResult, &v.CertificateStatus, &v.Outcome, &v.VerifiedBy, &v.VerifiedAt)
		if err == nil {
			view.LatestVerification = &v
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// ── read surfaces ────────────────────────────────────────────────────────────

func (p *PgGovernanceStore) GetSignerStatus(ctx context.Context, envelopeID string) (*domain.SignerStatusView, error) {
	tenantID := middleware.GetTenantID(ctx)
	var v domain.SignerStatusView
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		env, err := loadEnvelope(ctx, tx, tenantID, envelopeID, false)
		if err != nil {
			return err
		}
		parts, err := listParticipantsTx(ctx, tx, tenantID, envelopeID)
		if err != nil {
			return err
		}
		var digest *string
		if err := tx.QueryRow(ctx, `SELECT signer_set_digest FROM signature_envelopes WHERE envelope_id = $1`, envelopeID).Scan(&digest); err != nil {
			return err
		}
		v = domain.SignerStatusView{EnvelopeID: envelopeID, EnvelopeStatus: env.Status, PrimarySigner: env.SignerEmail,
			SignerSetDigest: deref(digest), Participants: parts, Total: len(parts)}
		for _, pt := range parts {
			switch pt.ParticipantState {
			case domain.ParticipantSigned:
				v.Signed++
			case domain.ParticipantDeclined:
				v.Declined++
			default:
				v.Pending++
			}
			if pt.Role == domain.RoleSigner && pt.AuthorityStatus == domain.AuthorityNotChecked {
				v.AuthorityUnchecked++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (p *PgGovernanceStore) ListAudit(ctx context.Context, envelopeID string) ([]domain.EnvelopeAuditEvent, error) {
	tenantID := middleware.GetTenantID(ctx)
	out := []domain.EnvelopeAuditEvent{}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		if _, err := loadEnvelope(ctx, tx, tenantID, envelopeID, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT audit_id, envelope_id, event_type, actor_id, detail, occurred_at FROM envelope_audit_events
			WHERE envelope_id = $1 AND tenant_id = $2 ORDER BY occurred_at, audit_id`, envelopeID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.EnvelopeAuditEvent
			var raw []byte
			if err := rows.Scan(&e.AuditID, &e.EnvelopeID, &e.EventType, &e.ActorID, &raw, &e.OccurredAt); err != nil {
				return err
			}
			_ = json.Unmarshal(raw, &e.Detail)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

func (p *PgGovernanceStore) Audit(ctx context.Context, envelopeID, eventType, actorID string, detail map[string]interface{}) error {
	return p.withTenant(ctx, func(tx pgx.Tx) error {
		return auditTx(ctx, tx, middleware.GetTenantID(ctx), envelopeID, eventType, actorID, detail)
	})
}

func (p *PgGovernanceStore) ParticipantEnvelope(ctx context.Context, participantID string) (string, error) {
	var envelopeID string
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT envelope_id FROM participants WHERE participant_id = $1 AND tenant_id = $2`,
			participantID, middleware.GetTenantID(ctx)).Scan(&envelopeID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrParticipantNotFound
	}
	return envelopeID, err
}
