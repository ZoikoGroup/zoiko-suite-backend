package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// PermitLifecycleStore is the LEG-10 round-2 persistence: maker-checker change requests, authority facts and conflicts,
// independent evidence verification, renewal history and permit-to-filing links. PgStore implements it. It is separate
// from PermitStore so existing PermitStore doubles are untouched.
type PermitLifecycleStore interface {
	RejectPermitApplication(ctx context.Context, id string, r domain.RejectApplicationRequest, today string, meta EventMeta) (*domain.Permit, error)
	RequestPermitChange(ctx context.Context, id string, r domain.ChangeRequestInput, today string, meta EventMeta) (*domain.PermitChangeRequest, error)
	ApprovePermitChange(ctx context.Context, id, requestID string, d domain.ChangeDecision, today string, meta EventMeta) (*domain.PermitChangeRequest, *domain.Permit, error)
	DeclinePermitChange(ctx context.Context, id, requestID string, d domain.ChangeDecision, today string, meta EventMeta) (*domain.PermitChangeRequest, error)
	ListPermitChangeRequests(ctx context.Context, id string) ([]domain.PermitChangeRequest, error)
	RecordAuthorityFact(ctx context.Context, id string, r domain.AuthorityFactRequest, today string, meta EventMeta) (*domain.AuthorityFact, *domain.PermitConflict, error)
	ListAuthorityFacts(ctx context.Context, id string) ([]domain.AuthorityFact, error)
	ListPermitConflicts(ctx context.Context, id string) ([]domain.PermitConflict, error)
	ResolvePermitConflict(ctx context.Context, id, conflictID string, r domain.ResolveConflictRequest, today string, meta EventMeta) (*domain.PermitConflict, error)
	VerifyPermitEvidence(ctx context.Context, id, evidenceID string, r domain.VerifyEvidenceRequest, meta EventMeta) (*domain.EvidenceVerification, error)
	ListPermitRenewals(ctx context.Context, id string) ([]domain.RenewalRecord, error)
	LinkPermitFiling(ctx context.Context, id string, r domain.FilingLinkRequest, meta EventMeta) (*domain.PermitFilingLink, error)
	UnlinkPermitFiling(ctx context.Context, id, filingID string, r domain.UnlinkRequest, meta EventMeta) (*domain.PermitFilingLink, error)
	ListPermitFilingLinks(ctx context.Context, id string, history bool) ([]domain.PermitFilingLink, error)
	AddAuthorityReference(ctx context.Context, id string, r domain.AuthorityReferenceRequest, today string, meta EventMeta) (*domain.AuthorityReference, error)
	ListAuthorityReferences(ctx context.Context, id string) ([]domain.AuthorityReference, error)
}

var _ PermitLifecycleStore = (*PgStore)(nil)

type permitEv struct {
	event  string
	detail map[string]interface{}
}

// changeEvents is change for commands that write more than one event. It locks the permit, checks the caller's
// expected version, runs fn, reloads the permit and writes each event with the reloaded permit.
func (s *PgStore) changeEvents(ctx context.Context, id, today string, meta EventMeta,
	fn func(ctx context.Context, tx pgx.Tx, p *domain.Permit) ([]permitEv, error)) (*domain.Permit, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	evs, err := fn(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	got, err := reloadPermit(ctx, tx, p, today)
	if err != nil {
		return nil, err
	}
	for _, e := range evs {
		if e.detail == nil {
			e.detail = map[string]interface{}{}
		}
		e.detail["from"] = p.Status
		if err := permitEmit(ctx, tx, got, e.event, meta, e.detail); err != nil {
			return nil, err
		}
	}
	return got, tx.Commit(ctx)
}

// loadAssurance derives how far the register's record of a permit can be relied on.
func loadAssurance(ctx context.Context, tx pgx.Tx, p *domain.Permit, today string) (*domain.PermitAssurance, error) {
	rows, err := tx.Query(ctx, `SELECT e.evidence_id, e.evidence_digest IS NOT NULL,
		COALESCE((SELECT v.status FROM permit_evidence_verifications v WHERE v.tenant_id = e.tenant_id AND v.evidence_id = e.evidence_id
		          ORDER BY v.verified_at DESC, v.verification_id DESC LIMIT 1), 'NOT_CHECKED')
		FROM permit_evidence e WHERE e.tenant_id = $1 AND e.permit_id = $2 AND e.evidence_role = 'GRANT'`, p.TenantID, p.PermitID)
	if err != nil {
		return nil, err
	}
	var grant []domain.GrantEvidenceState
	for rows.Next() {
		var g domain.GrantEvidenceState
		if err := rows.Scan(&g.EvidenceID, &g.HasDigest, &g.Status); err != nil {
			rows.Close()
			return nil, err
		}
		grant = append(grant, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var open int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM permit_conflicts WHERE tenant_id = $1 AND permit_id = $2 AND status = 'OPEN'`, p.TenantID, p.PermitID).Scan(&open); err != nil {
		return nil, err
	}
	a := domain.ComputeAssurance(*p, grant, open, today)
	return &a, nil
}

// ---- change requests (maker-checker) ----

const changeColumns = `request_id, permit_id, kind, status, reason, COALESCE(TO_CHAR(effective_on,'YYYY-MM-DD'),''), authority_action,
	COALESCE(evidence_ref,''), COALESCE(evidence_digest,''), payload, base_version, requested_by, requested_at,
	COALESCE(decided_by,''), decided_at, COALESCE(decision_note,'')`

func scanChange(r pgx.Row) (*domain.PermitChangeRequest, error) {
	var c domain.PermitChangeRequest
	var payload []byte
	if err := r.Scan(&c.RequestID, &c.PermitID, &c.Kind, &c.Status, &c.Reason, &c.EffectiveOn, &c.AuthorityAction, &c.EvidenceRef, &c.EvidenceDigest,
		&payload, &c.BaseVersion, &c.RequestedBy, &c.RequestedAt, &c.DecidedBy, &c.DecidedAt, &c.DecisionNote); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(payload, &c.Payload)
	return &c, nil
}

func statusAllowed(p domain.PermitStatus, kind string) bool {
	for _, st := range domain.ChangeKindStatuses[kind] {
		if st == p {
			return true
		}
	}
	return false
}

// correctedDates returns the dates a correction would leave, refusing an inconsistent result.
func correctedDates(p *domain.Permit, pl domain.ChangePayload) (issued, validFrom, expires string, err error) {
	issued, validFrom, expires = p.IssuedOn, p.ValidFrom, p.ExpiresOn
	if pl.IssuedOn != "" {
		issued = pl.IssuedOn
	}
	if pl.ValidFrom != "" {
		validFrom = pl.ValidFrom
	}
	if pl.ExpiresOn != "" {
		expires = pl.ExpiresOn
	}
	if expires != "" && validFrom != "" && expires < validFrom {
		return "", "", "", domain.ErrPermitCorrectionInvalid
	}
	return issued, validFrom, expires, nil
}

func (s *PgStore) RequestPermitChange(ctx context.Context, id string, r domain.ChangeRequestInput, today string, meta EventMeta) (*domain.PermitChangeRequest, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	// The request is bound to the version the requester saw (expected_version), else to the version it was raised on.
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	if !statusAllowed(p.Status, r.Kind) {
		return nil, domain.ErrPermitWrongStatus
	}
	if r.Kind == domain.ChangeCorrection {
		if _, _, _, err := correctedDates(p, r.Payload); err != nil {
			return nil, err
		}
	}
	if r.Kind == domain.ChangeVariation && r.Payload.NewExpiresOn != "" && p.ValidFrom != "" && r.Payload.NewExpiresOn < p.ValidFrom {
		return nil, domain.ErrPermitCorrectionInvalid
	}
	var dup bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM permit_change_requests WHERE tenant_id = $1 AND permit_id = $2 AND kind = $3 AND status = 'PENDING')`,
		p.TenantID, p.PermitID, r.Kind).Scan(&dup); err != nil {
		return nil, err
	}
	if dup {
		return nil, domain.ErrPermitChangeDuplicate
	}
	body, err := json.Marshal(r.Payload)
	if err != nil {
		return nil, err
	}
	rid := "pcr-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO permit_change_requests (request_id, tenant_id, permit_id, kind, reason, effective_on, authority_action,
		evidence_ref, evidence_digest, payload, base_version, requested_by)
		VALUES ($1,$2,$3,$4,$5,$6::date,$7,NULLIF($8,''),NULLIF($9,''),$10,$11,$12)`,
		rid, p.TenantID, p.PermitID, r.Kind, r.Reason, r.EffectiveOn, r.AuthorityAction, r.EvidenceRef, r.EvidenceDigest, body, p.RowVersion, meta.ActorID); err != nil {
		return nil, err
	}
	out, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeColumns+` FROM permit_change_requests WHERE request_id = $1 AND tenant_id = $2`, rid, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.change_requested", meta, map[string]interface{}{"request_id": rid, "kind": r.Kind,
		"authority_action": r.AuthorityAction, "evidence_ref": r.EvidenceRef, "base_version": p.RowVersion}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func loadChange(ctx context.Context, tx pgx.Tx, tenant, permitID, requestID string) (*domain.PermitChangeRequest, error) {
	c, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeColumns+` FROM permit_change_requests WHERE request_id = $1 AND permit_id = $2 AND tenant_id = $3 FOR UPDATE`,
		requestID, permitID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitChangeNotFound
	}
	return c, err
}

// ApprovePermitChange is the checker's step. The approver must differ from the requester, the permit must not have
// moved since the request, and the change is applied in the same transaction. Approval records the change against the
// request's evidence; it never stands in for an act of the authority.
func (s *PgStore) ApprovePermitChange(ctx context.Context, id, requestID string, d domain.ChangeDecision, today string, meta EventMeta) (*domain.PermitChangeRequest, *domain.Permit, error) {
	var req *domain.PermitChangeRequest
	p, err := s.changeEvents(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) ([]permitEv, error) {
		r, err := loadChange(ctx, tx, p.TenantID, id, requestID)
		if err != nil {
			return nil, err
		}
		if r.Status != "PENDING" {
			return nil, domain.ErrPermitChangeNotPending
		}
		if r.RequestedBy == meta.ActorID {
			return nil, domain.ErrPermitIndependence
		}
		if r.BaseVersion != p.RowVersion {
			return nil, &domain.VersionConflictError{Expected: r.BaseVersion, Current: p.RowVersion}
		}
		if !statusAllowed(p.Status, r.Kind) {
			return nil, domain.ErrPermitWrongStatus
		}
		detail := map[string]interface{}{"change_request_id": r.RequestID, "requested_by": r.RequestedBy, "approved_by": meta.ActorID,
			"maker_checker": true, "authority_action": r.AuthorityAction}
		sc := domain.StatusChangeRequest{Reason: r.Reason, EffectiveOn: r.EffectiveOn, EvidenceRef: r.EvidenceRef, EvidenceDigest: r.EvidenceDigest}
		var ev string
		var more map[string]interface{}
		switch r.Kind {
		case domain.ChangeSuspend:
			ev, more, err = applyStatusChange(ctx, tx, p, sc, domain.PermitSuspended, []domain.PermitStatus{domain.PermitActive}, "permit.suspended", meta)
		case domain.ChangeRevoke:
			ev, more, err = applyStatusChange(ctx, tx, p, sc, domain.PermitRevoked, []domain.PermitStatus{domain.PermitActive, domain.PermitSuspended}, "permit.revoked", meta)
		case domain.ChangeReinstate:
			if p.ConflictStatus == domain.ConflictAuthority {
				return nil, domain.ErrPermitAuthorityConflict
			}
			ev, more, err = applyStatusChange(ctx, tx, p, sc, domain.PermitActive, []domain.PermitStatus{domain.PermitSuspended}, "permit.reinstated", meta)
		case domain.ChangeVariation:
			if p.ConflictStatus == domain.ConflictAuthority {
				return nil, domain.ErrPermitAuthorityConflict
			}
			ev, more, err = applyVariation(ctx, tx, p, r, meta)
		case domain.ChangeCorrection:
			ev, more, err = applyCorrection(ctx, tx, p, r, meta)
		}
		if err != nil {
			return nil, err
		}
		for k, v := range more {
			detail[k] = v
		}
		if _, err := tx.Exec(ctx, `UPDATE permit_change_requests SET status = 'APPROVED', decided_by = $4, decided_at = now(), decision_note = NULLIF($5,'')
			WHERE request_id = $1 AND permit_id = $2 AND tenant_id = $3`, r.RequestID, p.PermitID, p.TenantID, meta.ActorID, d.Note); err != nil {
			return nil, err
		}
		return []permitEv{{event: ev, detail: detail}}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	req, err = scanChange(tx.QueryRow(ctx, `SELECT `+changeColumns+` FROM permit_change_requests WHERE request_id = $1 AND tenant_id = $2`, requestID, p.TenantID))
	if err != nil {
		return nil, nil, err
	}
	return req, p, nil
}

func applyVariation(ctx context.Context, tx pgx.Tx, p *domain.Permit, r *domain.PermitChangeRequest, meta EventMeta) (string, map[string]interface{}, error) {
	pl := r.Payload
	detail := map[string]interface{}{"evidence_ref": r.EvidenceRef, "previous_expires_on": p.ExpiresOn, "reason": r.Reason}
	if pl.NewExpiresOn != "" || pl.ExpiryPrecision != "" {
		newExp := p.ExpiresOn
		if pl.NewExpiresOn != "" {
			newExp = pl.NewExpiresOn
		}
		if newExp != "" && p.ValidFrom != "" && newExp < p.ValidFrom {
			return "", nil, domain.ErrPermitCorrectionInvalid
		}
		prec := p.ExpiryPrecision
		if pl.ExpiryPrecision != "" {
			prec = pl.ExpiryPrecision
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET expires_on = NULLIF($3,'')::date, expiry_precision = $4, updated_at = now() WHERE permit_id = $1 AND tenant_id = $2`,
			p.PermitID, p.TenantID, newExp, prec); err != nil {
			return "", nil, err
		}
		detail["new_expires_on"] = newExp
	}
	for _, c := range pl.AddConditions {
		if _, err := tx.Exec(ctx, `INSERT INTO permit_conditions (condition_id, tenant_id, permit_id, description, due_date, created_by) VALUES ($1,$2,$3,$4,NULLIF($5,'')::date,$6)`,
			"pcn-"+uuid.NewString(), p.TenantID, p.PermitID, c.Description, c.DueDate, meta.ActorID); err != nil {
			return "", nil, err
		}
	}
	for _, sc := range pl.AddScope {
		if _, err := tx.Exec(ctx, `INSERT INTO permit_scope_items (scope_id, tenant_id, permit_id, kind, value, detail, added_by) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			"psc-"+uuid.NewString(), p.TenantID, p.PermitID, sc.Kind, sc.Value, sc.Detail, meta.ActorID); err != nil {
			return "", nil, err
		}
	}
	detail["conditions_added"], detail["scope_items_added"] = len(pl.AddConditions), len(pl.AddScope)
	if err := insertEvidence(ctx, tx, p, r.EvidenceRef, r.EvidenceDigest, "AUTHORITY_ACTION", "Authority variation notice", meta.ActorID); err != nil {
		return "", nil, err
	}
	return "permit.varied", detail, nil
}

// applyCorrection changes recorded facts the authority's evidence shows to be wrong. The originals stay in the request
// payload, the permit history and the event, so nothing is overwritten without a trace.
func applyCorrection(ctx context.Context, tx pgx.Tx, p *domain.Permit, r *domain.PermitChangeRequest, meta EventMeta) (string, map[string]interface{}, error) {
	pl := r.Payload
	issued, from, exp, err := correctedDates(p, pl)
	if err != nil {
		return "", nil, err
	}
	no := p.PermitNo
	if pl.PermitNo != "" {
		no = pl.PermitNo
	}
	if p.SubmissionRef != "" && strings.EqualFold(strings.TrimSpace(no), p.SubmissionRef) {
		return "", nil, domain.ErrPermitSubmissionRefNotGrant
	}
	ip, vp, ep := p.IssuedPrecision, p.ValidFromPrecision, p.ExpiryPrecision
	if pl.IssuedPrecision != "" {
		ip = pl.IssuedPrecision
	}
	if pl.ValidFromPrecision != "" {
		vp = pl.ValidFromPrecision
	}
	if pl.ExpiryPrecision != "" {
		ep = pl.ExpiryPrecision
	}
	if _, err := tx.Exec(ctx, `UPDATE permits SET permit_no = $3, issued_on = NULLIF($4,'')::date, valid_from = NULLIF($5,'')::date, expires_on = NULLIF($6,'')::date,
		issued_precision = $7, valid_from_precision = $8, expiry_precision = $9, updated_at = now() WHERE permit_id = $1 AND tenant_id = $2`,
		p.PermitID, p.TenantID, no, issued, from, exp, ip, vp, ep); err != nil {
		return "", nil, err
	}
	changes := map[string]interface{}{}
	note := func(name, was, now string) {
		if was != now {
			changes[name] = map[string]string{"from": was, "to": now}
		}
	}
	note("permit_no", p.PermitNo, no)
	note("issued_on", p.IssuedOn, issued)
	note("valid_from", p.ValidFrom, from)
	note("expires_on", p.ExpiresOn, exp)
	note("issued_precision", p.IssuedPrecision, ip)
	note("valid_from_precision", p.ValidFromPrecision, vp)
	note("expiry_precision", p.ExpiryPrecision, ep)
	if err := insertEvidence(ctx, tx, p, r.EvidenceRef, r.EvidenceDigest, "AUTHORITY_ACTION", "Authority evidence for the correction", meta.ActorID); err != nil {
		return "", nil, err
	}
	return "permit.corrected", map[string]interface{}{"changes": changes, "evidence_ref": r.EvidenceRef, "reason": r.Reason}, nil
}

// DeclinePermitChange is the checker's refusal. The permit is not touched.
func (s *PgStore) DeclinePermitChange(ctx context.Context, id, requestID string, d domain.ChangeDecision, today string, meta EventMeta) (*domain.PermitChangeRequest, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	r, err := loadChange(ctx, tx, p.TenantID, id, requestID)
	if err != nil {
		return nil, err
	}
	if r.Status != "PENDING" {
		return nil, domain.ErrPermitChangeNotPending
	}
	if r.RequestedBy == meta.ActorID {
		return nil, domain.ErrPermitIndependence
	}
	if _, err := tx.Exec(ctx, `UPDATE permit_change_requests SET status = 'DECLINED', decided_by = $4, decided_at = now(), decision_note = NULLIF($5,'')
		WHERE request_id = $1 AND permit_id = $2 AND tenant_id = $3`, requestID, id, p.TenantID, meta.ActorID, d.Note); err != nil {
		return nil, err
	}
	out, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeColumns+` FROM permit_change_requests WHERE request_id = $1 AND tenant_id = $2`, requestID, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.change_declined", meta, map[string]interface{}{"request_id": requestID, "kind": r.Kind,
		"requested_by": r.RequestedBy, "declined_by": meta.ActorID, "note": d.Note}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) ListPermitChangeRequests(ctx context.Context, id string) ([]domain.PermitChangeRequest, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+changeColumns+` FROM permit_change_requests WHERE permit_id = $1 AND tenant_id = $2 ORDER BY requested_at, request_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitChangeRequest{}
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ---- authority facts and conflicts ----

const factColumns = `fact_id, permit_id, field, value, source, evidence_ref, COALESCE(evidence_digest,''), COALESCE(TO_CHAR(observed_on,'YYYY-MM-DD'),''), recorded_by, recorded_at`

func scanFact(r pgx.Row) (*domain.AuthorityFact, error) {
	var f domain.AuthorityFact
	if err := r.Scan(&f.FactID, &f.PermitID, &f.Field, &f.Value, &f.Source, &f.EvidenceRef, &f.EvidenceDigest, &f.ObservedOn, &f.RecordedBy, &f.RecordedAt); err != nil {
		return nil, err
	}
	return &f, nil
}

func loadFact(ctx context.Context, tx pgx.Tx, tenant, factID string) (*domain.AuthorityFact, error) {
	return scanFact(tx.QueryRow(ctx, `SELECT `+factColumns+` FROM permit_authority_facts WHERE fact_id = $1 AND tenant_id = $2`, factID, tenant))
}

const conflictColumns = `conflict_id, permit_id, field, fact_a_id, fact_b_id, status, routed_to, raised_by, raised_at,
	COALESCE(resolved_by,''), resolved_at, COALESCE(resolution,''), COALESCE(resolution_evidence_ref,''), COALESCE(accepted_fact_id,'')`

func loadConflict(ctx context.Context, tx pgx.Tx, tenant, permitID, conflictID string, lock bool) (*domain.PermitConflict, error) {
	q := `SELECT ` + conflictColumns + ` FROM permit_conflicts WHERE conflict_id = $1 AND permit_id = $2 AND tenant_id = $3`
	if lock {
		q += ` FOR UPDATE`
	}
	c, err := scanConflictRow(ctx, tx, tenant, tx.QueryRow(ctx, q, conflictID, permitID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitConflictNotFound
	}
	return c, err
}

func scanConflictRow(ctx context.Context, tx pgx.Tx, tenant string, r pgx.Row) (*domain.PermitConflict, error) {
	var c domain.PermitConflict
	var a, b string
	if err := r.Scan(&c.ConflictID, &c.PermitID, &c.Field, &a, &b, &c.Status, &c.RoutedTo, &c.RaisedBy, &c.RaisedAt,
		&c.ResolvedBy, &c.ResolvedAt, &c.Resolution, &c.ResolutionEvidenceRef, &c.AcceptedFactID); err != nil {
		return nil, err
	}
	fa, err := loadFact(ctx, tx, tenant, a)
	if err != nil {
		return nil, err
	}
	fb, err := loadFact(ctx, tx, tenant, b)
	if err != nil {
		return nil, err
	}
	c.FactA, c.FactB = *fa, *fb
	return &c, nil
}

func normFact(field, v string) string {
	v = strings.TrimSpace(v)
	if field == "STATUS" {
		return strings.ToUpper(v)
	}
	return v
}

// RecordAuthorityFact records what a regulator source states about a permit field. A fact that disagrees with the
// standing fact for that field opens an AUTHORITY_CONFLICT, routed to Legal: both facts stay exactly as recorded, the
// permit's own values are untouched, and affected certification is blocked until Legal resolves it.
func (s *PgStore) RecordAuthorityFact(ctx context.Context, id string, r domain.AuthorityFactRequest, today string, meta EventMeta) (*domain.AuthorityFact, *domain.PermitConflict, error) {
	var fact *domain.AuthorityFact
	var conflict *domain.PermitConflict
	_, err := s.changeEvents(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) ([]permitEv, error) {
		if p.Status.Final() {
			return nil, domain.ErrPermitWrongStatus
		}
		// The standing fact is read before the new one is written.
		var baseID, baseVal string
		var baseAt time.Time
		err := tx.QueryRow(ctx, `SELECT fact_id, value, recorded_at FROM permit_authority_facts WHERE tenant_id = $1 AND permit_id = $2 AND field = $3
			ORDER BY recorded_at DESC, fact_id DESC LIMIT 1`, p.TenantID, p.PermitID, r.Field).Scan(&baseID, &baseVal, &baseAt)
		hasBase := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if hasBase {
			var accID *string
			var resAt time.Time
			err := tx.QueryRow(ctx, `SELECT accepted_fact_id, resolved_at FROM permit_conflicts WHERE tenant_id = $1 AND permit_id = $2 AND field = $3 AND status = 'RESOLVED'
				ORDER BY resolved_at DESC LIMIT 1`, p.TenantID, p.PermitID, r.Field).Scan(&accID, &resAt)
			if err == nil && accID != nil && !resAt.Before(baseAt) {
				af, err := loadFact(ctx, tx, p.TenantID, *accID)
				if err != nil {
					return nil, err
				}
				baseID, baseVal = af.FactID, af.Value
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		fid := "paf-" + uuid.NewString()
		if _, err := tx.Exec(ctx, `INSERT INTO permit_authority_facts (fact_id, tenant_id, permit_id, field, value, source, evidence_ref, evidence_digest, observed_on, recorded_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),NULLIF($9,'')::date,$10)`,
			fid, p.TenantID, p.PermitID, r.Field, r.Value, r.Source, r.EvidenceRef, r.EvidenceDigest, r.ObservedOn, meta.ActorID); err != nil {
			return nil, err
		}
		fact, err = loadFact(ctx, tx, p.TenantID, fid)
		if err != nil {
			return nil, err
		}
		evs := []permitEv{{event: "permit.authority_fact_recorded", detail: map[string]interface{}{"fact_id": fid, "field": r.Field, "value": r.Value,
			"source": r.Source, "evidence_ref": r.EvidenceRef, "evidence_digest": r.EvidenceDigest, "stored_value_unchanged": true}}}
		if !hasBase || normFact(r.Field, baseVal) == normFact(r.Field, r.Value) {
			return evs, nil
		}
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM permit_conflicts WHERE tenant_id = $1 AND permit_id = $2 AND field = $3 AND status = 'OPEN')`,
			p.TenantID, p.PermitID, r.Field).Scan(&open); err != nil {
			return nil, err
		}
		if open {
			return evs, nil // the fact is kept; the open conflict for this field already blocks and routes
		}
		cid := "pcf-" + uuid.NewString()
		if _, err := tx.Exec(ctx, `INSERT INTO permit_conflicts (conflict_id, tenant_id, permit_id, field, fact_a_id, fact_b_id, raised_by) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			cid, p.TenantID, p.PermitID, r.Field, baseID, fid, meta.ActorID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET conflict_status = 'AUTHORITY_CONFLICT', updated_at = now() WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID); err != nil {
			return nil, err
		}
		conflict, err = loadConflict(ctx, tx, p.TenantID, p.PermitID, cid, false)
		if err != nil {
			return nil, err
		}
		return append(evs, permitEv{event: "permit.authority_conflict_raised", detail: map[string]interface{}{"conflict_id": cid, "field": r.Field,
			"fact_a_id": baseID, "fact_a_value": baseVal, "fact_b_id": fid, "fact_b_value": r.Value, "routed_to": "LEGAL",
			"certification_blocked": true, "deadlines_and_alerts_unchanged": true}}), nil
	})
	if err != nil {
		return nil, nil, err
	}
	return fact, conflict, nil
}

func (s *PgStore) ListAuthorityFacts(ctx context.Context, id string) ([]domain.AuthorityFact, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+factColumns+` FROM permit_authority_facts WHERE permit_id = $1 AND tenant_id = $2 ORDER BY recorded_at, fact_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.AuthorityFact{}
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *PgStore) ListPermitConflicts(ctx context.Context, id string) ([]domain.PermitConflict, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	rows, err := tx.Query(ctx, `SELECT conflict_id FROM permit_conflicts WHERE permit_id = $1 AND tenant_id = $2 ORDER BY raised_at, conflict_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []domain.PermitConflict{}
	for _, c := range ids {
		pc, err := loadConflict(ctx, tx, tenant, id, c, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *pc)
	}
	return out, nil
}

// ResolvePermitConflict is Legal's resolution. The resolver must be independent of whoever raised the conflict and of
// both fact recorders. It records a decision and the clarifying evidence; neither fact is edited or removed, and the
// permit's own values change only through an authoritative correction.
func (s *PgStore) ResolvePermitConflict(ctx context.Context, id, conflictID string, r domain.ResolveConflictRequest, today string, meta EventMeta) (*domain.PermitConflict, error) {
	var out *domain.PermitConflict
	_, err := s.changeEvents(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) ([]permitEv, error) {
		c, err := loadConflict(ctx, tx, p.TenantID, id, conflictID, true)
		if err != nil {
			return nil, err
		}
		if c.Status != "OPEN" {
			return nil, domain.ErrPermitConflictResolved
		}
		if meta.ActorID == c.RaisedBy || meta.ActorID == c.FactA.RecordedBy || meta.ActorID == c.FactB.RecordedBy {
			return nil, domain.ErrPermitIndependence
		}
		if r.AcceptedFactID != "" && r.AcceptedFactID != c.FactA.FactID && r.AcceptedFactID != c.FactB.FactID {
			return nil, domain.ErrPermitBadAcceptedFact
		}
		if _, err := tx.Exec(ctx, `UPDATE permit_conflicts SET status = 'RESOLVED', resolved_by = $4, resolved_at = clock_timestamp(), resolution = $5,
			resolution_evidence_ref = $6, accepted_fact_id = NULLIF($7,'') WHERE conflict_id = $1 AND permit_id = $2 AND tenant_id = $3`,
			conflictID, id, p.TenantID, meta.ActorID, r.Resolution, r.EvidenceRef, r.AcceptedFactID); err != nil {
			return nil, err
		}
		if err := insertEvidence(ctx, tx, p, r.EvidenceRef, "", "AUTHORITY_ACTION", "Authority clarification recorded with the conflict resolution", meta.ActorID); err != nil {
			return nil, err
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM permit_conflicts WHERE tenant_id = $1 AND permit_id = $2 AND status = 'OPEN'`, p.TenantID, p.PermitID).Scan(&open); err != nil {
			return nil, err
		}
		if open == 0 && !p.Status.Final() && p.ConflictStatus != domain.ConflictNone {
			if _, err := tx.Exec(ctx, `UPDATE permits SET conflict_status = 'NONE', updated_at = now() WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID); err != nil {
				return nil, err
			}
		}
		out, err = loadConflict(ctx, tx, p.TenantID, id, conflictID, false)
		if err != nil {
			return nil, err
		}
		return []permitEv{{event: "permit.authority_conflict_resolved", detail: map[string]interface{}{"conflict_id": conflictID, "field": c.Field,
			"resolution": r.Resolution, "evidence_ref": r.EvidenceRef, "accepted_fact_id": r.AcceptedFactID, "open_conflicts_remaining": open,
			"permit_values_unchanged": true}}}, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---- evidence verification ----

// VerifyPermitEvidence records an independent reviewer's decision on one evidence item. The verifier must differ from
// whoever linked it, and only evidence with a digest can be verified.
//
// VERIFIED is impossible without the vault check (ZS-LEG-DEC-055 S8): the object behind document_ref is fetched through
// the ObjectVerifier, its digest recomputed and compared in constant time with the recorded one, and its immutable
// version recorded with the independent verifier. A missing object, a mismatch, an absent version or a vault that is
// not connected all refuse (EvidenceCheckError); a definitive failure is also recorded as REJECTED so it blocks
// certification. It is never the authority's confirmation.
func (s *PgStore) VerifyPermitEvidence(ctx context.Context, id, evidenceID string, r domain.VerifyEvidenceRequest, meta EventMeta) (*domain.EvidenceVerification, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	var addedBy, docRef string
	var digest *string
	err = tx.QueryRow(ctx, `SELECT added_by, document_ref, evidence_digest FROM permit_evidence WHERE evidence_id = $1 AND permit_id = $2 AND tenant_id = $3`, evidenceID, id, p.TenantID).Scan(&addedBy, &docRef, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitEvidenceNotFound
	}
	if err != nil {
		return nil, err
	}
	if addedBy == meta.ActorID {
		return nil, domain.ErrPermitIndependence
	}
	if r.Status == "VERIFIED" && digest == nil {
		return nil, domain.ErrPermitEvidenceNoDigest
	}
	status, note, checkResult, objVersion, objDigest := r.Status, r.Note, "REVIEWER_DECISION", "", ""
	var checkErr *domain.EvidenceCheckError
	if r.Status == "VERIFIED" {
		vf := s.verifier
		if vf == nil {
			vf = domain.NotConnectedVerifier{}
		}
		obj, ferr := vf.FetchAndDigest(ctx, p.TenantID, docRef)
		checkResult = domain.EvaluateObjectCheck(*digest, obj, ferr)
		if checkResult != domain.CheckVerified {
			checkErr = &domain.EvidenceCheckError{Code: checkResult}
			if checkResult == domain.CheckNotConnected || checkResult == domain.CheckVaultError {
				return nil, checkErr // inconclusive: nothing was checked, so nothing is recorded
			}
			status, note = "REJECTED", "vault check failed: "+checkResult
		} else {
			objVersion, objDigest = obj.ObjectVersion, obj.RecomputedDigest
		}
	}
	v := &domain.EvidenceVerification{VerificationID: "pev-" + uuid.NewString(), PermitID: id, EvidenceID: evidenceID, Status: status, VerifiedBy: meta.ActorID, Note: note,
		VaultObjectVersion: objVersion, VaultDigest: objDigest, CheckResult: checkResult}
	if err := tx.QueryRow(ctx, `INSERT INTO permit_evidence_verifications (verification_id, tenant_id, permit_id, evidence_id, status, verified_by, note, vault_object_version, vault_digest, check_result)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),NULLIF($9,''),$10) RETURNING verified_at`, v.VerificationID, p.TenantID, id, evidenceID, status, meta.ActorID, note, objVersion, objDigest, checkResult).Scan(&v.VerifiedAt); err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.evidence_reviewed", meta, map[string]interface{}{"evidence_id": evidenceID, "status": status, "note": note,
		"check_result": checkResult, "vault_object_version": objVersion, "verified_by": meta.ActorID, "authority_confirmation": false,
		"verification_status": domain.VerificationUnverified}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if checkErr != nil {
		return v, checkErr // recorded as REJECTED; the caller is told why VERIFIED was refused
	}
	return v, nil
}

// AddAuthorityReference records a reference an authority issued, against its evidence. It never changes the permit: a
// reference of any type is not proof of grant, and the record is always UNVERIFIED (no authority adapter).
func (s *PgStore) AddAuthorityReference(ctx context.Context, id string, r domain.AuthorityReferenceRequest, today string, meta EventMeta) (*domain.AuthorityReference, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if r.JurisdictionID != p.JurisdictionID {
		return nil, domain.ErrReferenceJurisdiction
	}
	ref := &domain.AuthorityReference{ReferenceID: "par-" + uuid.NewString(), PermitID: id, IssuingAuthority: r.IssuingAuthority, ReferenceType: r.ReferenceType,
		ReferenceLabel: r.ReferenceLabel, ReferenceValue: r.ReferenceValue, JurisdictionID: r.JurisdictionID, ReferenceDate: r.ReferenceDate,
		EvidenceRef: r.EvidenceRef, EvidenceDigest: r.EvidenceDigest, RecordedBy: meta.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO permit_authority_references (reference_id, tenant_id, permit_id, issuing_authority, reference_type, reference_label, reference_value,
		jurisdiction_id, reference_date, evidence_ref, evidence_digest, recorded_by) VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9::date,$10,NULLIF($11,''),$12) RETURNING recorded_at`,
		ref.ReferenceID, p.TenantID, id, r.IssuingAuthority, r.ReferenceType, r.ReferenceLabel, r.ReferenceValue, r.JurisdictionID, r.ReferenceDate, r.EvidenceRef, r.EvidenceDigest, meta.ActorID).Scan(&ref.RecordedAt); err != nil {
		return nil, err
	}
	// so it travels as an authority fact with kind AUTHORITY_REFERENCE.
	if err := permitEmit(ctx, tx, p, "permit.authority_fact_recorded", meta, map[string]interface{}{"kind": "AUTHORITY_REFERENCE", "reference_id": ref.ReferenceID, "reference_type": r.ReferenceType,
		"reference_label": r.ReferenceLabel, "issuing_authority": r.IssuingAuthority, "jurisdiction_id": r.JurisdictionID, "reference_date": r.ReferenceDate,
		"evidence_ref": r.EvidenceRef, "proves_grant": false, "verification_status": domain.VerificationUnverified, "stored_permit_unchanged": true}); err != nil {
		return nil, err
	}
	return ref, tx.Commit(ctx)
}

func (s *PgStore) ListAuthorityReferences(ctx context.Context, id string) ([]domain.AuthorityReference, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT reference_id, permit_id, issuing_authority, reference_type, COALESCE(reference_label,''), reference_value, jurisdiction_id,
		TO_CHAR(reference_date,'YYYY-MM-DD'), evidence_ref, COALESCE(evidence_digest,''), recorded_by, recorded_at
		FROM permit_authority_references WHERE permit_id = $1 AND tenant_id = $2 ORDER BY recorded_at, reference_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.AuthorityReference{}
	for rows.Next() {
		var x domain.AuthorityReference
		if err := rows.Scan(&x.ReferenceID, &x.PermitID, &x.IssuingAuthority, &x.ReferenceType, &x.ReferenceLabel, &x.ReferenceValue, &x.JurisdictionID,
			&x.ReferenceDate, &x.EvidenceRef, &x.EvidenceDigest, &x.RecordedBy, &x.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ---- renewal history ----

func (s *PgStore) ListPermitRenewals(ctx context.Context, id string) ([]domain.RenewalRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT renewal_id, permit_id, event, application_ref, TO_CHAR(occurred_on,'YYYY-MM-DD'),
		COALESCE(TO_CHAR(previous_expires_on,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(new_expires_on,'YYYY-MM-DD'),''), COALESCE(evidence_ref,''), recorded_by, recorded_at
		FROM permit_renewals WHERE permit_id = $1 AND tenant_id = $2 ORDER BY recorded_at, renewal_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RenewalRecord{}
	for rows.Next() {
		var x domain.RenewalRecord
		if err := rows.Scan(&x.RenewalID, &x.PermitID, &x.Event, &x.ApplicationRef, &x.OccurredOn, &x.PreviousExpiresOn, &x.NewExpiresOn, &x.EvidenceRef, &x.RecordedBy, &x.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ---- permit-to-filing links ----

const linkColumns = `link_id, permit_id, filing_id, link_version, state, relation, reason, recorded_by, recorded_at`

func scanLink(r pgx.Row) (*domain.PermitFilingLink, error) {
	var l domain.PermitFilingLink
	if err := r.Scan(&l.LinkID, &l.PermitID, &l.FilingID, &l.LinkVersion, &l.State, &l.Relation, &l.Reason, &l.RecordedBy, &l.RecordedAt); err != nil {
		return nil, err
	}
	return &l, nil
}

func latestLink(ctx context.Context, tx pgx.Tx, tenant, permitID, filingID string) (*domain.PermitFilingLink, error) {
	l, err := scanLink(tx.QueryRow(ctx, `SELECT `+linkColumns+` FROM permit_filing_links WHERE tenant_id = $1 AND permit_id = $2 AND filing_id = $3
		ORDER BY link_version DESC LIMIT 1`, tenant, permitID, filingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return l, err
}

// LinkPermitFiling links a permit to a filing of the SAME legal entity in the same tenant. A link is versioned: an
// unlinked filing can be linked again and the earlier versions remain as lineage.
func (s *PgStore) LinkPermitFiling(ctx context.Context, id string, r domain.FilingLinkRequest, meta EventMeta) (*domain.PermitFilingLink, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	var entity string
	err = tx.QueryRow(ctx, `SELECT legal_entity_id FROM filing_requirements WHERE filing_id = $1 AND tenant_id = $2`, r.FilingID, p.TenantID).Scan(&entity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitFilingNotFound
	}
	if err != nil {
		return nil, err
	}
	if entity != p.LegalEntityID {
		return nil, domain.ErrPermitLinkScope
	}
	cur, err := latestLink(ctx, tx, p.TenantID, p.PermitID, r.FilingID)
	if err != nil {
		return nil, err
	}
	next := 1
	if cur != nil {
		if cur.State == "LINKED" {
			return nil, domain.ErrPermitLinkExists
		}
		next = cur.LinkVersion + 1
	}
	lid := "pfl-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO permit_filing_links (link_id, tenant_id, permit_id, filing_id, link_version, state, relation, reason, recorded_by)
		VALUES ($1,$2,$3,$4,$5,'LINKED',$6,$7,$8)`, lid, p.TenantID, p.PermitID, r.FilingID, next, r.Relation, r.Reason, meta.ActorID); err != nil {
		return nil, err
	}
	out, err := scanLink(tx.QueryRow(ctx, `SELECT `+linkColumns+` FROM permit_filing_links WHERE link_id = $1 AND tenant_id = $2`, lid, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.filing_linked", meta, map[string]interface{}{"filing_id": r.FilingID, "link_version": next, "relation": r.Relation}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) UnlinkPermitFiling(ctx context.Context, id, filingID string, r domain.UnlinkRequest, meta EventMeta) (*domain.PermitFilingLink, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	cur, err := latestLink(ctx, tx, p.TenantID, p.PermitID, filingID)
	if err != nil {
		return nil, err
	}
	if cur == nil || cur.State != "LINKED" {
		return nil, domain.ErrPermitNotLinked
	}
	lid := "pfl-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO permit_filing_links (link_id, tenant_id, permit_id, filing_id, link_version, state, relation, reason, recorded_by)
		VALUES ($1,$2,$3,$4,$5,'UNLINKED',$6,$7,$8)`, lid, p.TenantID, p.PermitID, filingID, cur.LinkVersion+1, cur.Relation, r.Reason, meta.ActorID); err != nil {
		return nil, err
	}
	out, err := scanLink(tx.QueryRow(ctx, `SELECT `+linkColumns+` FROM permit_filing_links WHERE link_id = $1 AND tenant_id = $2`, lid, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.filing_unlinked", meta, map[string]interface{}{"filing_id": filingID, "link_version": cur.LinkVersion + 1, "reason": r.Reason}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// ListPermitFilingLinks lists the current links, or with history the whole version lineage.
func (s *PgStore) ListPermitFilingLinks(ctx context.Context, id string, history bool) ([]domain.PermitFilingLink, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + linkColumns + ` FROM permit_filing_links l WHERE permit_id = $1 AND tenant_id = $2`
	if !history {
		q += ` AND state = 'LINKED' AND link_version = (SELECT max(link_version) FROM permit_filing_links x WHERE x.tenant_id = l.tenant_id AND x.permit_id = l.permit_id AND x.filing_id = l.filing_id)`
	}
	rows, err := tx.Query(ctx, q+` ORDER BY filing_id, link_version`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitFilingLink{}
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}
