package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// QuarantineStore is the supervised reconciliation of QUARANTINED dispute cases (migration 000012). It is separate from
// DisputeStore so existing doubles are untouched; the handler enables the routes when the dispute store implements it.
type QuarantineStore interface {
	// ListQuarantinedDisputes is the supervisor's read: cases whose reconciliation_status is QUARANTINED (or RECONCILED),
	// with their quarantine reason and every reconciliation proposal.
	// It is paged (limit/offset, oldest quarantine first) and also returns the total matching the filter.
	ListQuarantinedDisputes(ctx context.Context, reconciliationStatus string, limit, offset int) ([]domain.QuarantinedDispute, int, error)
	ProposeQuarantineReconciliation(ctx context.Context, disputeID string, req domain.ProposeQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error)
	ApproveQuarantineReconciliation(ctx context.Context, disputeID, reconciliationID string, req domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error)
	RejectQuarantineReconciliation(ctx context.Context, disputeID, reconciliationID string, req domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error)
}

var _ QuarantineStore = (*PgStore)(nil)

// ExpectedDisputeVersionFrom reports the case row_version a command was sent with.
func ExpectedDisputeVersionFrom(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedDisputeVersionKey{}).(int64)
	return v, ok
}

const qrecColumns = `reconciliation_id, dispute_id, obligation_id, legal_entity_id, status, case_status_at_proposal, case_outcome_at_proposal,
	case_row_version_at_proposal, target_state, outcome_code, reason, scope_items, evidence_refs, policy_version,
	TO_CHAR(decision_date,'YYYY-MM-DD'), TO_CHAR(effective_date,'YYYY-MM-DD'), remedy_command_refs, proposed_by, proposed_subject,
	proposed_at, decided_by, decided_subject, decided_at, decision_note, correlation_id`

func scanQRec(row pgx.Row) (*domain.QuarantineReconciliation, error) {
	var r domain.QuarantineReconciliation
	var status, caseStatus, target, outcome string
	var caseOutcome *string
	var items, evidence, remedy []byte
	err := row.Scan(&r.ReconciliationID, &r.DisputeID, &r.ObligationID, &r.LegalEntityID, &status, &caseStatus, &caseOutcome,
		&r.CaseRowVersionAtProposal, &target, &outcome, &r.Reason, &items, &evidence, &r.PolicyVersion,
		&r.DecisionDate, &r.EffectiveDate, &remedy, &r.ProposedBy, &r.ProposedSubject,
		&r.ProposedAt, &r.DecidedBy, &r.DecidedSubject, &r.DecidedAt, &r.DecisionNote, &r.CorrelationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrQuarantineReconciliationNotFound
		}
		return nil, err
	}
	r.Status, r.CaseStatusAtProposal = domain.ReconciliationStatus(status), domain.DisputeStatus(caseStatus)
	r.TargetState, r.OutcomeCode = domain.DisputeStatus(target), domain.OutcomeCode(outcome)
	if caseOutcome != nil {
		oc := domain.OutcomeCode(*caseOutcome)
		r.CaseOutcomeAtProposal = &oc
	}
	r.ScopeItems, r.EvidenceRefs, r.RemedyCommandRefs = []domain.ScopeItem{}, []string{}, []string{}
	_ = json.Unmarshal(items, &r.ScopeItems)
	_ = json.Unmarshal(evidence, &r.EvidenceRefs)
	_ = json.Unmarshal(remedy, &r.RemedyCommandRefs)
	return &r, nil
}

func listQuarantineReconciliations(ctx context.Context, tx pgx.Tx, tenantID, disputeID string) ([]domain.QuarantineReconciliation, error) {
	rows, err := tx.Query(ctx, `SELECT `+qrecColumns+` FROM obligation_dispute_quarantine_reconciliations
		WHERE tenant_id=$1 AND dispute_id=$2 ORDER BY proposed_at, reconciliation_id`, tenantID, disputeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.QuarantineReconciliation{}
	for rows.Next() {
		r, err := scanQRec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *PgStore) ListQuarantinedDisputes(ctx context.Context, reconciliationStatus string, limit, offset int) ([]domain.QuarantinedDispute, int, error) {
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	if offset < 0 {
		offset = 0
	}
	if reconciliationStatus == "" {
		reconciliationStatus = "QUARANTINED"
	}
	if reconciliationStatus != "QUARANTINED" && reconciliationStatus != "RECONCILED" {
		return nil, 0, domain.InvalidFact("reconciliation_status must be QUARANTINED or RECONCILED")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM obligation_dispute_quarantine q
		JOIN obligation_disputes d ON d.tenant_id = q.tenant_id AND d.dispute_id = q.dispute_id
		WHERE q.tenant_id=$1 AND d.reconciliation_status=$2`, tenantID, reconciliationStatus).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(ctx, `SELECT d.dispute_id, d.obligation_id, d.legal_entity_id, d.status, d.outcome_code, d.raised_by, d.row_version,
		d.reconciliation_status, q.reason, q.quarantined_at
		FROM obligation_dispute_quarantine q
		JOIN obligation_disputes d ON d.tenant_id = q.tenant_id AND d.dispute_id = q.dispute_id
		WHERE q.tenant_id=$1 AND d.reconciliation_status=$2 ORDER BY q.quarantined_at, d.dispute_id LIMIT $3 OFFSET $4`, tenantID, reconciliationStatus, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	out := []domain.QuarantinedDispute{}
	for rows.Next() {
		var q domain.QuarantinedDispute
		var status string
		var outcome *string
		if err := rows.Scan(&q.DisputeID, &q.ObligationID, &q.LegalEntityID, &status, &outcome, &q.RaisedBy, &q.RowVersion,
			&q.ReconciliationStatus, &q.QuarantineReason, &q.QuarantinedAt); err != nil {
			rows.Close()
			return nil, 0, err
		}
		q.Status = domain.DisputeStatus(status)
		if outcome != nil {
			oc := domain.OutcomeCode(*outcome)
			q.OutcomeCode = &oc
		}
		out = append(out, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	for i := range out {
		if out[i].Reconciliations, err = listQuarantineReconciliations(ctx, tx, tenantID, out[i].DisputeID); err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// reconcileScope is what the three commands share: attribution, the obligation lock (taken, never written, so the
// reconciliation serialises with every ordinary command), the case lock with its mandatory expected row_version.
type reconcileScope struct {
	tx       pgx.Tx
	tenantID string
	a        Audit
	d        *domain.Dispute
}

func (s *PgStore) beginReconcile(ctx context.Context, disputeID string) (*reconcileScope, error) {
	if _, ok := ExpectedDisputeVersionFrom(ctx); !ok {
		return nil, domain.ErrExpectedVersionRequired
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*reconcileScope, error) { _ = tx.Rollback(ctx); return nil, err }
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return fail(err)
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return fail(ErrAuditMissing)
	}
	var obligationID string
	if err := tx.QueryRow(ctx, `SELECT obligation_id FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2`, disputeID, tenantID).Scan(&obligationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(domain.ErrDisputeNotFound)
		}
		return fail(err)
	}
	// Lock order is always obligation, then case.
	if _, err := s.lockObligation(ctx, tx, obligationID, tenantID); err != nil {
		return fail(err)
	}
	d, err := s.lockDispute(ctx, tx, disputeID, tenantID)
	if err != nil {
		return fail(err)
	}
	if d.ReconciliationStatus != "QUARANTINED" || !(d.Status == domain.DisputeResolved || d.Status == domain.DisputeWithdrawn) {
		return fail(domain.ErrDisputeNotQuarantined)
	}
	return &reconcileScope{tx: tx, tenantID: tenantID, a: a, d: d}, nil
}

// sharesIdentity reports whether two principals match on actor or subject identity (a delegate counts as the principal).
func sharesIdentity(a1, a2 Audit) bool {
	for _, x := range []string{a1.ActorID, a1.Subject()} {
		for _, y := range []string{a2.ActorID, a2.Subject()} {
			if strings.TrimSpace(x) != "" && strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(y)) {
				return true
			}
		}
	}
	return false
}

// ProposeQuarantineReconciliation records the reviewer's chosen mapping for a quarantined case. It changes nothing on the
// case or the obligation: the case stays QUARANTINED until a different principal approves.
func (s *PgStore) ProposeQuarantineReconciliation(ctx context.Context, disputeID string, req domain.ProposeQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	sc, err := s.beginReconcile(ctx, disputeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sc.tx.Rollback(ctx) }()
	d, a, tx := sc.d, sc.a, sc.tx
	if sameParty(d, a) {
		return nil, domain.ErrQuarantineProposerNotIndependent
	}
	now := time.Now().UTC()
	rec := &domain.QuarantineReconciliation{ReconciliationID: "qrec-" + uuid.NewString(), DisputeID: d.DisputeID, ObligationID: d.ObligationID,
		LegalEntityID: d.LegalEntityID, Status: domain.ReconciliationProposed, CaseStatusAtProposal: d.Status, CaseOutcomeAtProposal: d.OutcomeCode,
		CaseRowVersionAtProposal: d.RowVersion, TargetState: req.TargetState, OutcomeCode: req.OutcomeCode, Reason: req.Reason, ScopeItems: req.ScopeItems,
		EvidenceRefs: req.EvidenceRefs, PolicyVersion: req.PolicyVersion, DecisionDate: req.DecisionDate, EffectiveDate: req.EffectiveDate,
		RemedyCommandRefs: req.RemedyCommandRefs, ProposedBy: a.ActorID, ProposedSubject: a.Subject(), ProposedAt: now, CorrelationID: a.CorrelationID,
		CaseRowVersion: d.RowVersion}
	var caseOutcome any
	if d.OutcomeCode != nil {
		caseOutcome = string(*d.OutcomeCode)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_quarantine_reconciliations
		(reconciliation_id, tenant_id, dispute_id, obligation_id, legal_entity_id, status, case_status_at_proposal, case_outcome_at_proposal,
		 case_row_version_at_proposal, target_state, outcome_code, reason, scope_items, evidence_refs, policy_version, decision_date, effective_date,
		 remedy_command_refs, proposed_by, proposed_subject, proposed_at, correlation_id)
		VALUES ($1,$2,$3,$4,$5,'PROPOSED',$6,$7,$8,$9,$10,$11,$12,$13,$14,$15::date,$16::date,$17,$18,$19,$20,$21)`,
		rec.ReconciliationID, sc.tenantID, d.DisputeID, d.ObligationID, d.LegalEntityID, string(d.Status), caseOutcome, d.RowVersion,
		string(rec.TargetState), string(rec.OutcomeCode), rec.Reason, itemsJSON(rec.ScopeItems), refsJSON(rec.EvidenceRefs), rec.PolicyVersion,
		rec.DecisionDate, rec.EffectiveDate, refsJSON(rec.RemedyCommandRefs), rec.ProposedBy, rec.ProposedSubject, now, rec.CorrelationID); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return nil, domain.ErrQuarantineReconciliationPending
		}
		return nil, fmt.Errorf("insert quarantine reconciliation: %w", err)
	}
	if err := appendDisputeEvent(ctx, tx, d, d.Status, d.Status, a.ActorID,
		fmt.Sprintf("quarantine reconciliation %s proposed: %s/%s (%s)", rec.ReconciliationID, rec.TargetState, rec.OutcomeCode, rec.Reason), rec.EvidenceRefs); err != nil {
		return nil, err
	}
	if err := s.emitReconciliation(ctx, tx, sc, "obligation.dispute_quarantine_reconciliation_proposed", rec); err != nil {
		return nil, err
	}
	return rec, tx.Commit(ctx)
}

func (s *PgStore) emitReconciliation(ctx context.Context, tx pgx.Tx, sc *reconcileScope, eventType string, rec *domain.QuarantineReconciliation) error {
	payload := struct {
		*domain.Dispute
		QuarantineReconciliation *domain.QuarantineReconciliation `json:"quarantine_reconciliation"`
	}{sc.d, rec}
	return s.emit(ctx, tx, sc.tenantID, eventType, sc.d.ObligationID, sc.d.LegalEntityID, payload)
}

func (s *PgStore) ApproveQuarantineReconciliation(ctx context.Context, disputeID, reconciliationID string, req domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	return s.decideQuarantineReconciliation(ctx, disputeID, reconciliationID, req, true)
}

func (s *PgStore) RejectQuarantineReconciliation(ctx context.Context, disputeID, reconciliationID string, req domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	return s.decideQuarantineReconciliation(ctx, disputeID, reconciliationID, req, false)
}

// decideQuarantineReconciliation is the checker's step. The case lock serialises concurrent decisions: the loser sees a
// moved row_version (version_conflict) or an already-decided proposal. Approving is the only place a quarantined case's
// reconciliation_status moves, and it moves only that (the database guard refuses anything more).
func (s *PgStore) decideQuarantineReconciliation(ctx context.Context, disputeID, reconciliationID string, req domain.DecideQuarantineReconciliationRequest, approve bool) (*domain.QuarantineReconciliation, error) {
	if err := req.Validate(!approve); err != nil {
		return nil, err
	}
	sc, err := s.beginReconcile(ctx, disputeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sc.tx.Rollback(ctx) }()
	d, a, tx := sc.d, sc.a, sc.tx
	rec, err := scanQRec(tx.QueryRow(ctx, `SELECT `+qrecColumns+` FROM obligation_dispute_quarantine_reconciliations
		WHERE tenant_id=$1 AND dispute_id=$2 AND reconciliation_id=$3 FOR UPDATE`, sc.tenantID, disputeID, reconciliationID))
	if err != nil {
		return nil, err
	}
	if rec.Status != domain.ReconciliationProposed {
		return nil, domain.ErrQuarantineReconciliationDecided
	}
	proposer := Audit{ActorID: rec.ProposedBy, SubjectID: rec.ProposedSubject}
	if sharesIdentity(a, proposer) || sameParty(d, a) {
		return nil, domain.ErrQuarantineMakerChecker
	}
	if err := checkOriginalDecider(ctx, tx, sc.tenantID, d, a); err != nil {
		return nil, err
	}
	if approve {
		if err := checkSuccessorAccounted(ctx, tx, sc.tenantID, rec); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	status := domain.ReconciliationRejected
	if approve {
		status = domain.ReconciliationApproved
	}
	var note any
	if req.Note != "" {
		note = req.Note
	}
	if _, err := tx.Exec(ctx, `UPDATE obligation_dispute_quarantine_reconciliations SET status=$1, decided_by=$2, decided_subject=$3, decided_at=$4, decision_note=$5
		WHERE tenant_id=$6 AND reconciliation_id=$7`, string(status), a.ActorID, a.Subject(), now, note, sc.tenantID, reconciliationID); err != nil {
		return nil, fmt.Errorf("decide quarantine reconciliation: %w", err)
	}
	rec.Status, rec.DecidedBy, rec.DecidedAt = status, &a.ActorID, &now
	sub := a.Subject()
	rec.DecidedSubject = &sub
	if req.Note != "" {
		rec.DecisionNote = &req.Note
	}
	rec.CaseRowVersion = d.RowVersion
	eventType, text := "obligation.dispute_quarantine_reconciliation_rejected", fmt.Sprintf("quarantine reconciliation %s rejected: %s", reconciliationID, req.Note)
	if approve {
		// Only the reconciliation columns move; status, outcome and the decision facts stay as quarantined.
		cn := fmt.Sprintf("reconciled by %s: %s/%s (%s); original row preserved, see obligation_dispute_quarantine", reconciliationID, rec.TargetState, rec.OutcomeCode, rec.Reason)
		var rv int64
		if err := tx.QueryRow(ctx, `UPDATE obligation_disputes SET reconciliation_status='RECONCILED', reconciliation_note=$1, reconciled_by=$2, reconciled_at=$3,
			quarantine_reconciliation_id=$4, updated_at=$3 WHERE dispute_id=$5 AND tenant_id=$6 RETURNING row_version`,
			cn, a.ActorID, now, reconciliationID, disputeID, sc.tenantID).Scan(&rv); err != nil {
			return nil, fmt.Errorf("mark case reconciled: %w", err)
		}
		rec.CaseRowVersion = rv
		d.ReconciliationStatus, d.ReconciliationNote, d.ReconciledBy, d.ReconciledAt, d.RowVersion, d.UpdatedAt = "RECONCILED", &cn, &a.ActorID, &now, rv, now
		eventType, text = "obligation.dispute_quarantine_reconciliation_approved", fmt.Sprintf("quarantine reconciliation %s approved: %s/%s", reconciliationID, rec.TargetState, rec.OutcomeCode)
		if err := insertDisputeEvidence(ctx, tx, d, rec.EvidenceRefs, fmt.Sprintf("dispute %s quarantine reconciliation %s", d.DisputeID, reconciliationID), a.ActorID); err != nil {
			return nil, err
		}
	}
	if err := appendDisputeEvent(ctx, tx, d, d.Status, d.Status, a.ActorID, text, rec.EvidenceRefs); err != nil {
		return nil, err
	}
	if err := s.emitReconciliation(ctx, tx, sc, eventType, rec); err != nil {
		return nil, err
	}
	return rec, tx.Commit(ctx)
}

// checkOriginalDecider refuses a decision by the principal who originally decided the closed case (resolved_by,
// resolved_subject, withdrawn_by) or who recorded a successor decision on it. This is in addition to independence from
// the proposer and the raiser; migration 000014 repeats the rule in the database.
func checkOriginalDecider(ctx context.Context, tx pgx.Tx, tenantID string, d *domain.Dispute, a Audit) error {
	deciders := []string{}
	for _, p := range []*string{d.ResolvedBy, d.ResolvedSubject, d.WithdrawnBy} {
		if p != nil {
			deciders = append(deciders, *p)
		}
	}
	succ, err := listSuccessors(ctx, tx, tenantID, d.DisputeID)
	if err != nil {
		return err
	}
	for _, sd := range succ {
		deciders = append(deciders, sd.AdjudicatorID, sd.AdjudicatorSubject)
	}
	for _, o := range deciders {
		for _, x := range []string{a.ActorID, a.Subject()} {
			if strings.TrimSpace(o) != "" && strings.EqualFold(strings.TrimSpace(o), strings.TrimSpace(x)) {
				return domain.ErrQuarantineOriginalDecider
			}
		}
	}
	return nil
}

// checkSuccessorAccounted is the conservative reading of Q8 ("correct through authorized, versioned successor remedy or
// supervised reconciliation"): a successor decision is the current authorised decision of the case and a reconciliation
// may not silently replace it. With a successor recorded, an approval is allowed only when the proposal maps the case to
// RESOLVED with exactly the outcome of the latest successor (the reconciliation then agrees with it); anything else is
// refused 409 quarantine_successor_conflict. The check runs under the case lock, so a successor recorded after the
// proposal is seen. Rejecting a proposal is never blocked by a successor.
func checkSuccessorAccounted(ctx context.Context, tx pgx.Tx, tenantID string, rec *domain.QuarantineReconciliation) error {
	succ, err := listSuccessors(ctx, tx, tenantID, rec.DisputeID)
	if err != nil {
		return err
	}
	if len(succ) == 0 {
		return nil
	}
	latest := succ[len(succ)-1]
	if rec.TargetState == domain.DisputeResolved && rec.OutcomeCode == latest.OutcomeCode {
		return nil
	}
	return domain.ErrQuarantineSuccessorConflict
}
