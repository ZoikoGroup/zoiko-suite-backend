package containment

// Tenant-wide emergency containment (directive ZS-LEG-DEC-055, L21).
//
// A tenant-wide switch BLOCKS every command class of the service (everything in ClassList(), including classes added
// later) for every legal entity of one tenant. It is block-only like a per-entity switch: it never relaxes a gate, a
// refused command is not queued or replayed, and expiry is a review deadline, never a release.
//
// It is governed separately from per-entity switches: own tables (legal_tenant_containment and its audit), own actions
// (CONTAINMENT_TENANT_WIDE_*) and a stricter flow, each step by a different person:
//
//	propose (A) -> approve (B) -> ENGAGED -> review (C, evidence) -> restore-approve (D) -> restore (E, reconciliation)
//
// The distinct-person rules, the guarded state machine and the one-open-switch-per-tenant rule are enforced by the
// database (migration 000015) as well as here. The containment routes themselves are never gated, so a contained tenant
// can still run the restore flow; they still fail closed when authorization is unavailable.
//
// This file is deliberately free of command-specific logic so the same package can be copied into sibling services
// (only classes.go and emit.go differ between copies).

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Tenant-wide event types (legacy names; each service maps them to its own canonical type).
const (
	EventTenantRequested       = "tenant_containment.requested"
	EventTenantEngaged         = "tenant_containment.engaged"
	EventTenantCancelled       = "tenant_containment.cancelled"
	EventTenantReviewed        = "tenant_containment.reviewed"
	EventTenantRestoreApproved = "tenant_containment.restore_approved"
	EventTenantRestored        = "tenant_containment.restored"
)

// DefaultTenantWindow is the review deadline used when a proposal names none (design L21 Q8 default). MaxWindow bounds it.
const DefaultTenantWindow = 72 * time.Hour

// Stable codes of the tenant-wide flow (those shared with per-entity switches keep their code).
var (
	ErrTenantAlreadyOpen = coded(409, "containment_already_open", "a tenant-wide containment switch for this tenant is already proposed or engaged")
	ErrTenantNotFound    = coded(404, "containment_switch_not_found", "tenant-wide containment switch not found")
	ErrTenantConfirm     = coded(422, "tenant_confirmation_mismatch", "confirm_tenant_id must equal the tenant this request acts on")
	ErrTenantIndependent = coded(403, "containment_actor_not_independent", "requester, approver, reviewer, restore approver and restorer must be five different people")
	ErrTenantRestoreReq  = coded(422, "containment_restore_requirements_unmet", "restore needs recorded evidence, an independent review, an independent restore approval and a backlog reconciliation reference")
)

// TenantSwitch is one tenant-wide containment switch.
type TenantSwitch struct {
	TenantSwitchID string     `json:"tenant_switch_id"`
	TenantID       string     `json:"tenant_id"`
	Status         Status     `json:"status"`
	IncidentRef    string     `json:"incident_ref"`
	Purpose        string     `json:"purpose"`
	RequestedBy    string     `json:"requested_by"`
	RequestedAt    time.Time  `json:"requested_at"`
	ApprovedBy     *string    `json:"approved_by,omitempty"`
	ApprovedAt     *time.Time `json:"approved_at,omitempty"`
	ExpiresAt      time.Time  `json:"expires_at"`
	// OverdueReview is true once an ENGAGED switch is past expires_at. It keeps blocking.
	OverdueReview     bool       `json:"overdue_review"`
	// ReviewDueSoon is set only on the review-due-soon alert event (F6): the review deadline is inside the alert window. It is
	// never stored and never read back; the switch is unchanged by the alert.
	ReviewDueSoon bool `json:"review_due_soon,omitempty"`
	// OverdueRepeatCount is set only on a review-overdue alert event, and only when CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL is
	// configured (Q7): the number of whole intervals elapsed since the deadline (0 = the first announcement window). Never stored.
	OverdueRepeatCount *int64 `json:"overdue_repeat_count,omitempty"`
	EvidenceRef       *string    `json:"evidence_ref,omitempty"`
	ReviewRef         *string    `json:"review_ref,omitempty"`
	ReviewedBy        *string    `json:"reviewed_by,omitempty"`
	ReviewedAt        *time.Time `json:"reviewed_at,omitempty"`
	RestoreApprovedBy *string    `json:"restore_approved_by,omitempty"`
	RestoreApprovedAt *time.Time `json:"restore_approved_at,omitempty"`
	ReconciliationRef *string    `json:"reconciliation_ref,omitempty"`
	RestoredBy        *string    `json:"restored_by,omitempty"`
	RestoredAt        *time.Time `json:"restored_at,omitempty"`
	RowVersion        int64      `json:"row_version"`
}

// TenantAuditEntry is one row of the append-only history of a tenant-wide switch.
type TenantAuditEntry struct {
	AuditID        int64             `json:"audit_id"`
	TenantSwitchID string            `json:"tenant_switch_id"`
	IncidentRef    string            `json:"incident_ref"`
	Action         string            `json:"action"`
	ActorID        string            `json:"actor_id"`
	CorrelationID  string            `json:"correlation_id,omitempty"`
	FromStatus     string            `json:"from_status,omitempty"`
	ToStatus       string            `json:"to_status"`
	RowVersion     int64             `json:"row_version"`
	Detail         map[string]string `json:"detail,omitempty"`
	At             time.Time         `json:"at"`
}

// TenantProposeRequest asks to engage a tenant-wide switch. ExpiresAt is optional (default 72 h, at most 30 days).
type TenantProposeRequest struct {
	IncidentRef     string    `json:"incident_ref"`
	Purpose         string    `json:"purpose"`
	ConfirmTenantID string    `json:"confirm_tenant_id"`
	ExpiresAt       time.Time `json:"expires_at"`
}

func (r TenantProposeRequest) validate(now time.Time) error {
	switch {
	case strings.TrimSpace(r.IncidentRef) == "":
		return coded(400, "validation_failed", "incident_ref is required")
	case len(strings.TrimSpace(r.Purpose)) < 10:
		return coded(400, "validation_failed", "purpose is required (at least 10 characters): say what is being contained and why")
	case !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now):
		return coded(400, "validation_failed", "expires_at must be in the future")
	case r.ExpiresAt.After(now.Add(MaxWindow)):
		return coded(400, "validation_failed", "expires_at may be at most 30 days ahead; extend by proposing again")
	}
	return nil
}

const tenantColumns = `tenant_switch_id, tenant_id, status, incident_ref, purpose, requested_by, requested_at, approved_by, approved_at,
	expires_at, evidence_ref, review_ref, reviewed_by, reviewed_at, restore_approved_by, restore_approved_at, reconciliation_ref,
	restored_by, restored_at, row_version`

func scanTenantSwitch(row pgx.Row) (*TenantSwitch, error) {
	var sw TenantSwitch
	var status string
	if err := row.Scan(&sw.TenantSwitchID, &sw.TenantID, &status, &sw.IncidentRef, &sw.Purpose, &sw.RequestedBy, &sw.RequestedAt,
		&sw.ApprovedBy, &sw.ApprovedAt, &sw.ExpiresAt, &sw.EvidenceRef, &sw.ReviewRef, &sw.ReviewedBy, &sw.ReviewedAt,
		&sw.RestoreApprovedBy, &sw.RestoreApprovedAt, &sw.ReconciliationRef, &sw.RestoredBy, &sw.RestoredAt, &sw.RowVersion); err != nil {
		return nil, err
	}
	sw.Status = Status(status)
	sw.OverdueReview = sw.Status == StatusEngaged && time.Now().After(sw.ExpiresAt)
	return &sw, nil
}

func confirmTenant(confirm, tenant string) error {
	if strings.TrimSpace(confirm) == "" || confirm != tenant {
		return ErrTenantConfirm
	}
	return nil
}

func (s *Store) tenantRecord(ctx context.Context, tx pgx.Tx, sw *TenantSwitch, action, from string, a Audit, detail map[string]string) error {
	if a.ActorID == "" {
		return errors.New("tenant containment audit: actor is required")
	}
	if detail == nil {
		detail = map[string]string{}
	}
	_, err := tx.Exec(ctx, `INSERT INTO legal_tenant_containment_audit (tenant_switch_id, tenant_id, incident_ref, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, sw.TenantSwitchID, sw.TenantID, sw.IncidentRef, action, a.ActorID, a.CorrelationID, from, string(sw.Status), sw.RowVersion, detail)
	return err
}

// tenantLock reads the switch under a row lock and compares the caller's expected version.
func (s *Store) tenantLock(ctx context.Context, tx pgx.Tx, tenant, id string, expected int64) (*TenantSwitch, error) {
	if expected < 1 {
		return nil, ErrExpectedVersionRequired
	}
	sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTenantNotFound
	}
	if err != nil {
		return nil, err
	}
	if sw.RowVersion != expected {
		return nil, &ConflictError{Expected: expected, Current: sw.RowVersion}
	}
	return sw, nil
}

func same(actor string, others ...*string) bool {
	for _, o := range others {
		if o != nil && *o == actor {
			return true
		}
	}
	return false
}

// TenantPropose records a request to engage a tenant-wide switch. It blocks nothing until a different person approves it.
func (s *Store) TenantPropose(ctx context.Context, req TenantProposeRequest, a Audit) (*TenantSwitch, error) {
	now := time.Now()
	if err := req.validate(now); err != nil {
		return nil, err
	}
	expires := req.ExpiresAt
	if expires.IsZero() {
		expires = now.Add(DefaultTenantWindow)
	}
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := confirmTenant(req.ConfirmTenantID, tenant); err != nil {
		return nil, err
	}
	id := "tcsw-" + uuid.NewString()
	sw, err := scanTenantSwitch(tx.QueryRow(ctx, `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, status, incident_ref, purpose, requested_by, expires_at)
		VALUES ($1,$2,'PROPOSED',$3,$4,$5,$6) RETURNING `+tenantColumns, id, tenant, strings.TrimSpace(req.IncidentRef), strings.TrimSpace(req.Purpose), a.ActorID, expires.UTC()))
	if isUnique(err) {
		return nil, ErrTenantAlreadyOpen
	}
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, sw, "REQUESTED", "", a, map[string]string{"purpose": sw.Purpose}); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantRequested, sw, a); err != nil {
		return nil, err
	}
	return sw, tx.Commit(ctx)
}

// TenantApprove engages a PROPOSED switch. The approver must differ from the requester.
func (s *Store) TenantApprove(ctx context.Context, id string, expected int64, confirmTenantID string, a Audit) (*TenantSwitch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := confirmTenant(confirmTenantID, tenant); err != nil {
		return nil, err
	}
	sw, err := s.tenantLock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusProposed {
		return nil, ErrInvalidState
	}
	if a.ActorID == sw.RequestedBy {
		return nil, ErrSelfApproval
	}
	if !time.Now().Before(sw.ExpiresAt) {
		return nil, ErrExpired
	}
	out, err := scanTenantSwitch(tx.QueryRow(ctx, `UPDATE legal_tenant_containment SET status='ENGAGED', approved_by=$3, approved_at=clock_timestamp()
		WHERE tenant_switch_id=$1 AND tenant_id=$2 RETURNING `+tenantColumns, id, tenant, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, out, "ENGAGED", string(sw.Status), a, nil); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantEngaged, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// TenantCancel withdraws a PROPOSED switch. An ENGAGED switch is lifted only through TenantRestore.
func (s *Store) TenantCancel(ctx context.Context, id string, expected int64, a Audit) (*TenantSwitch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.tenantLock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusProposed {
		return nil, ErrInvalidState
	}
	out, err := scanTenantSwitch(tx.QueryRow(ctx, `UPDATE legal_tenant_containment SET status='CANCELLED' WHERE tenant_switch_id=$1 AND tenant_id=$2 RETURNING `+tenantColumns, id, tenant))
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, out, "CANCELLED", string(sw.Status), a, nil); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantCancelled, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// TenantReview records the evidence and the independent review that precede the restore approval. The reviewer must
// differ from the requester and the approver. A later review replaces an earlier one until the restore is approved
// (both stay in the audit trail).
func (s *Store) TenantReview(ctx context.Context, id string, expected int64, evidenceRef, reviewRef string, a Audit) (*TenantSwitch, error) {
	evidenceRef, reviewRef = strings.TrimSpace(evidenceRef), strings.TrimSpace(reviewRef)
	if evidenceRef == "" || reviewRef == "" {
		return nil, coded(400, "validation_failed", "evidence_ref and review_ref are required")
	}
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.tenantLock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusEngaged || sw.RestoreApprovedBy != nil {
		return nil, ErrInvalidState
	}
	if a.ActorID == sw.RequestedBy || same(a.ActorID, sw.ApprovedBy) {
		return nil, ErrTenantIndependent
	}
	out, err := scanTenantSwitch(tx.QueryRow(ctx, `UPDATE legal_tenant_containment SET evidence_ref=$3, review_ref=$4, reviewed_by=$5, reviewed_at=clock_timestamp()
		WHERE tenant_switch_id=$1 AND tenant_id=$2 RETURNING `+tenantColumns, id, tenant, evidenceRef, reviewRef, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, out, "REVIEWED", string(sw.Status), a, map[string]string{"evidence_ref": evidenceRef, "review_ref": reviewRef}); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantReviewed, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// TenantRestoreApprove records the independent approval of the restore. It needs a review on record, and an approver who
// is none of the requester, the approver and the reviewer.
func (s *Store) TenantRestoreApprove(ctx context.Context, id string, expected int64, confirmTenantID string, a Audit) (*TenantSwitch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := confirmTenant(confirmTenantID, tenant); err != nil {
		return nil, err
	}
	sw, err := s.tenantLock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusEngaged || sw.RestoreApprovedBy != nil {
		return nil, ErrInvalidState
	}
	if sw.EvidenceRef == nil || sw.ReviewRef == nil || sw.ReviewedBy == nil {
		return nil, ErrTenantRestoreReq
	}
	if a.ActorID == sw.RequestedBy || same(a.ActorID, sw.ApprovedBy, sw.ReviewedBy) {
		return nil, ErrTenantIndependent
	}
	out, err := scanTenantSwitch(tx.QueryRow(ctx, `UPDATE legal_tenant_containment SET restore_approved_by=$3, restore_approved_at=clock_timestamp()
		WHERE tenant_switch_id=$1 AND tenant_id=$2 RETURNING `+tenantColumns, id, tenant, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, out, "RESTORE_APPROVED", string(sw.Status), a, nil); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantRestoreApproved, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// TenantRestore lifts an ENGAGED switch. It needs evidence, an independent review, an independent restore approval and a
// backlog reconciliation reference on record, and an actor who is none of the four people before. Nothing that was refused
// while the switch was engaged is replayed: restoring lifts the block going forward only. Per-entity switches that are
// engaged keep blocking.
func (s *Store) TenantRestore(ctx context.Context, id string, expected int64, confirmTenantID, reconciliationRef string, a Audit) (*TenantSwitch, error) {
	reconciliationRef = strings.TrimSpace(reconciliationRef)
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := confirmTenant(confirmTenantID, tenant); err != nil {
		return nil, err
	}
	sw, err := s.tenantLock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusEngaged {
		return nil, ErrInvalidState
	}
	if sw.EvidenceRef == nil || sw.ReviewRef == nil || sw.ReviewedBy == nil || sw.RestoreApprovedBy == nil || reconciliationRef == "" {
		return nil, ErrTenantRestoreReq
	}
	if a.ActorID == sw.RequestedBy || same(a.ActorID, sw.ApprovedBy, sw.ReviewedBy, sw.RestoreApprovedBy) {
		return nil, ErrTenantIndependent
	}
	out, err := scanTenantSwitch(tx.QueryRow(ctx, `UPDATE legal_tenant_containment SET status='RESTORED', reconciliation_ref=$3, restored_by=$4, restored_at=clock_timestamp()
		WHERE tenant_switch_id=$1 AND tenant_id=$2 RETURNING `+tenantColumns, id, tenant, reconciliationRef, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.tenantRecord(ctx, tx, out, "RESTORED", string(sw.Status), a, map[string]string{"reconciliation_ref": reconciliationRef}); err != nil {
		return nil, err
	}
	if err := emitTenant(ctx, tx, EventTenantRestored, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *Store) TenantGet(ctx context.Context, id string) (*TenantSwitch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := scanTenantSwitch(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_switch_id=$1 AND tenant_id=$2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTenantNotFound
	}
	return sw, err
}

// TenantList returns every tenant-wide switch of the tenant, newest first.
func (s *Store) TenantList(ctx context.Context) ([]TenantSwitch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+tenantColumns+` FROM legal_tenant_containment WHERE tenant_id=$1 ORDER BY requested_at DESC, tenant_switch_id`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TenantSwitch{}
	for rows.Next() {
		sw, err := scanTenantSwitch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sw)
	}
	return out, rows.Err()
}

func (s *Store) TenantHistory(ctx context.Context, id string) ([]TenantAuditEntry, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT audit_id, tenant_switch_id, incident_ref, action, actor_id, correlation_id, from_status, to_status, row_version, detail, at
		FROM legal_tenant_containment_audit WHERE tenant_switch_id=$1 AND tenant_id=$2 ORDER BY audit_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TenantAuditEntry{}
	for rows.Next() {
		var e TenantAuditEntry
		if err := rows.Scan(&e.AuditID, &e.TenantSwitchID, &e.IncidentRef, &e.Action, &e.ActorID, &e.CorrelationID, &e.FromStatus, &e.ToStatus, &e.RowVersion, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
