// Package containment is Round 2 directive Q13: scoped emergency disable switches.
//
// A containment switch only BLOCKS one command class for one legal entity. It never relaxes a gate: while a switch is
// ENGAGED the command is refused before it reaches its normal checks, and when the switch is lifted the command meets
// exactly the checks it always met. Reads, authorized evidence capture, lawful mitigation, alerts, reconciliation and
// the recording of results that arrive from outside are never gated by this package.
//
// Policy choices (see the migration header for the data-level enforcement):
//   - Default deny. If the switch table cannot be read, the contained command classes are refused (503
//     containment_unavailable); an unreadable configuration is never treated as "not contained".
//   - Engaging is dual-approved: one actor requests, a different actor approves.
//   - Expiry is a review deadline, not a release. An ENGAGED switch that has passed expires_at keeps blocking and is
//     reported overdue; it is lifted only by Restore, which needs evidence, an independent review and a backlog
//     reconciliation reference from actors independent of the engagers. Silent lapse would be a restore without evidence.
//   - A per-entity switch is scoped to tenant + legal entity + command class. Tenant-wide emergency containment (L21) is a
//     separate, separately governed switch (tenantwide.go); Check consults both in one transaction.
//
// This file is deliberately free of command-specific logic so the same package can be copied into sibling services; only
// classes.go and emit.go differ between copies (the other copies are board-resolutions-svc, contract-lifecycle-svc and the sibling legal services).
package containment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/google/uuid"

	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

type Status string

const (
	StatusProposed  Status = "PROPOSED"
	StatusEngaged   Status = "ENGAGED"
	StatusRestored  Status = "RESTORED"
	StatusCancelled Status = "CANCELLED"
)

// MaxWindow bounds how far ahead a switch's review deadline may be set.
const MaxWindow = 30 * 24 * time.Hour

// Event types (legacy names; each service maps them to its own canonical type).
const (
	EventRequested = "containment.switch.requested"
	EventEngaged   = "containment.switch.engaged"
	EventCancelled = "containment.switch.cancelled"
	EventReviewed  = "containment.switch.reviewed"
	EventRestored  = "containment.switch.restored"
)

type Switch struct {
	SwitchID      string       `json:"switch_id"`
	TenantID      string       `json:"tenant_id"`
	LegalEntityID string       `json:"legal_entity_id"`
	CommandClass  CommandClass `json:"command_class"`
	Status        Status       `json:"status"`
	Purpose       string       `json:"purpose"`
	RequestedBy   string       `json:"requested_by"`
	RequestedAt   time.Time    `json:"requested_at"`
	ApprovedBy    *string      `json:"approved_by,omitempty"`
	ApprovedAt    *time.Time   `json:"approved_at,omitempty"`
	ExpiresAt     time.Time    `json:"expires_at"`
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
	ReconciliationRef *string    `json:"reconciliation_ref,omitempty"`
	RestoredBy        *string    `json:"restored_by,omitempty"`
	RestoredAt        *time.Time `json:"restored_at,omitempty"`
	RowVersion        int64      `json:"row_version"`
}

type AuditEntry struct {
	AuditID       int64             `json:"audit_id"`
	SwitchID      string            `json:"switch_id"`
	Action        string            `json:"action"`
	ActorID       string            `json:"actor_id"`
	CorrelationID string            `json:"correlation_id,omitempty"`
	FromStatus    string            `json:"from_status,omitempty"`
	ToStatus      string            `json:"to_status"`
	RowVersion    int64             `json:"row_version"`
	Detail        map[string]string `json:"detail,omitempty"`
	At            time.Time         `json:"at"`
}

// Audit names the actor of one command.
type Audit struct{ ActorID, CorrelationID string }

// Coded is an error with a stable code and the HTTP status it maps to.
type Coded struct {
	Status int
	Code   string
	Msg    string
}

func (e *Coded) Error() string { return e.Code + ": " + e.Msg }

func coded(status int, code, msg string) *Coded { return &Coded{Status: status, Code: code, Msg: msg} }

// Stable codes. ErrContained and ErrUnavailable are what a gated command answers.
var (
	ErrUnavailable = coded(503, "containment_unavailable", "containment configuration could not be read, so the command was refused (default deny)")
	ErrNotFound    = coded(404, "containment_switch_not_found", "containment switch not found")
	ErrAlreadyOpen = coded(409, "containment_already_open", "a containment switch for this legal entity and command class is already proposed or engaged")
	ErrInvalidState = coded(409, "containment_invalid_state", "the switch is not in a state that allows this change")
	ErrExpired     = coded(409, "containment_proposal_expired", "the proposal passed its expiry before it was approved; propose it again")
	ErrSelfApproval = coded(403, "self_approval_not_allowed", "the approver must differ from the requester")
	ErrNotIndependent = coded(403, "containment_actor_not_independent", "the reviewer and the restorer must each differ from the requester and approver, and from each other")
	ErrRestoreRequirements = coded(422, "containment_restore_requirements_unmet", "restore needs recorded evidence, an independent review and a backlog reconciliation reference")
	ErrExpectedVersionRequired = coded(428, "expected_version_required", "expected_version is required")
)

// Scope names what a switch that refused a command covers.
const (
	ScopeEntity     = "ENTITY"
	ScopeTenantWide = "TENANT_WIDE"
)

// ContainedError is the refusal a contained command answers with. Scope is ScopeEntity (the zero value is treated the
// same) or ScopeTenantWide; for a tenant-wide refusal SwitchID is the tenant switch id.
type ContainedError struct {
	SwitchID string
	Class    CommandClass
	Purpose  string
	Scope    string
}

func (e *ContainedError) Error() string {
	return fmt.Sprintf("containment_active: %s is contained by switch %s", e.Class, e.SwitchID)
}

// ConflictError is a stale expected_version.
type ConflictError struct{ Expected, Current int64 }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("version_conflict: expected row_version %d, current is %d", e.Expected, e.Current)
}

// Guard is what a command consults before it runs. A nil error is the only "go ahead"; every other answer refuses.
type Guard interface {
	Check(ctx context.Context, legalEntityID string, class CommandClass) error
}

// Store is the PostgreSQL store of switches. It is also the Guard.
type Store struct {
	pool *pgxpool.Pool
	// overdueRepeat (CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL, Q7): zero (the default) announces a review-overdue switch once;
	// a positive interval re-announces a still-overdue switch once per elapsed interval. It never changes a switch.
	overdueRepeat time.Duration
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// WithReviewOverdueRepeat returns a copy of the store that repeats the review-overdue alert of a still-overdue switch once per
// interval (Q7). A zero or negative interval is the default: announce once. It never releases, restores or changes a switch.
func (s *Store) WithReviewOverdueRepeat(interval time.Duration) *Store {
	c := *s
	if interval > 0 {
		c.overdueRepeat = interval
	} else {
		c.overdueRepeat = 0
	}
	return &c
}

var _ Guard = (*Store)(nil)

func (s *Store) begin(ctx context.Context) (pgx.Tx, string, error) {
	tenant := middleware.GetTenantID(ctx)
	if tenant == "" {
		return nil, "", errors.New("tenant scope missing")
	}
	if s == nil || s.pool == nil {
		return nil, "", errors.New("containment store has no database")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", err
	}
	return tx, tenant, nil
}

// Check refuses with *ContainedError while an ENGAGED tenant-wide switch covers the tenant (every class, every entity) or
// an ENGAGED switch covers (tenant, legalEntityID, class), and with ErrUnavailable when that cannot be determined: a
// missing scope, a missing store, or any database error (including either table being unreadable). Both tables are read
// in one statement of one transaction; a tenant-wide switch is reported first.
func (s *Store) Check(ctx context.Context, legalEntityID string, class CommandClass) error {
	if legalEntityID == "" || !ValidClass(class) {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var scope, id, purpose string
	err = tx.QueryRow(ctx, `SELECT scope, id, purpose FROM (
			SELECT 1 AS rank, 'TENANT_WIDE' AS scope, tenant_switch_id AS id, purpose FROM legal_tenant_containment
				WHERE tenant_id=$1 AND status='ENGAGED'
			UNION ALL
			SELECT 2 AS rank, 'ENTITY' AS scope, switch_id AS id, purpose FROM legal_containment_switches
				WHERE tenant_id=$1 AND legal_entity_id=$2 AND command_class=$3 AND status='ENGAGED'
		) c ORDER BY rank LIMIT 1`,
		tenant, legalEntityID, string(class)).Scan(&scope, &id, &purpose)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return ErrUnavailable
	}
	return &ContainedError{SwitchID: id, Class: class, Purpose: purpose, Scope: scope}
}

const switchColumns = `switch_id, tenant_id, legal_entity_id, command_class, status, purpose, requested_by, requested_at,
	approved_by, approved_at, expires_at, evidence_ref, review_ref, reviewed_by, reviewed_at, reconciliation_ref,
	restored_by, restored_at, row_version`

func scanSwitch(row pgx.Row) (*Switch, error) {
	var sw Switch
	var class, status string
	if err := row.Scan(&sw.SwitchID, &sw.TenantID, &sw.LegalEntityID, &class, &status, &sw.Purpose, &sw.RequestedBy, &sw.RequestedAt,
		&sw.ApprovedBy, &sw.ApprovedAt, &sw.ExpiresAt, &sw.EvidenceRef, &sw.ReviewRef, &sw.ReviewedBy, &sw.ReviewedAt,
		&sw.ReconciliationRef, &sw.RestoredBy, &sw.RestoredAt, &sw.RowVersion); err != nil {
		return nil, err
	}
	sw.CommandClass, sw.Status = CommandClass(class), Status(status)
	sw.OverdueReview = sw.Status == StatusEngaged && time.Now().After(sw.ExpiresAt)
	return &sw, nil
}

type ProposeRequest struct {
	LegalEntityID string       `json:"legal_entity_id"`
	CommandClass  CommandClass `json:"command_class"`
	Purpose       string       `json:"purpose"`
	ExpiresAt     time.Time    `json:"expires_at"`
}

func (r ProposeRequest) validate(now time.Time) error {
	switch {
	case strings.TrimSpace(r.LegalEntityID) == "":
		return coded(400, "validation_failed", "legal_entity_id is required")
	case !ValidClass(r.CommandClass):
		return coded(400, "validation_failed", "command_class must be one of "+ClassList())
	case len(strings.TrimSpace(r.Purpose)) < 10:
		return coded(400, "validation_failed", "purpose is required (at least 10 characters): say what is being contained and why")
	case r.ExpiresAt.IsZero() || !r.ExpiresAt.After(now):
		return coded(400, "validation_failed", "expires_at is required and must be in the future")
	case r.ExpiresAt.After(now.Add(MaxWindow)):
		return coded(400, "validation_failed", "expires_at may be at most 30 days ahead; extend by proposing again")
	}
	return nil
}

func (s *Store) record(ctx context.Context, tx pgx.Tx, sw *Switch, action, from string, a Audit, detail map[string]string) error {
	if a.ActorID == "" {
		return errors.New("containment audit: actor is required")
	}
	if detail == nil {
		detail = map[string]string{}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO legal_containment_audit (switch_id, tenant_id, action, actor_id, correlation_id, from_status, to_status, row_version, detail)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, sw.SwitchID, sw.TenantID, action, a.ActorID, a.CorrelationID, from, string(sw.Status), sw.RowVersion, detail); err != nil {
		return err
	}
	return nil
}

// lock reads the switch under a row lock and compares the caller's expected version.
func (s *Store) lock(ctx context.Context, tx pgx.Tx, tenant, id string, expected int64) (*Switch, error) {
	if expected < 1 {
		return nil, ErrExpectedVersionRequired
	}
	sw, err := scanSwitch(tx.QueryRow(ctx, `SELECT `+switchColumns+` FROM legal_containment_switches WHERE switch_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if sw.RowVersion != expected {
		return nil, &ConflictError{Expected: expected, Current: sw.RowVersion}
	}
	return sw, nil
}

func isUnique(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// Propose records a request to engage a switch. It blocks nothing until a different actor approves it.
func (s *Store) Propose(ctx context.Context, req ProposeRequest, a Audit) (*Switch, error) {
	if err := req.validate(time.Now()); err != nil {
		return nil, err
	}
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id := "csw-" + uuid.NewString()
	sw, err := scanSwitch(tx.QueryRow(ctx, `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, status, purpose, requested_by, expires_at)
		VALUES ($1,$2,$3,$4,'PROPOSED',$5,$6,$7) RETURNING `+switchColumns, id, tenant, req.LegalEntityID, string(req.CommandClass), strings.TrimSpace(req.Purpose), a.ActorID, req.ExpiresAt.UTC()))
	if isUnique(err) {
		return nil, ErrAlreadyOpen
	}
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, tx, sw, "REQUESTED", "", a, map[string]string{"purpose": sw.Purpose}); err != nil {
		return nil, err
	}
	if err := emit(ctx, tx, EventRequested, sw, a); err != nil {
		return nil, err
	}
	return sw, tx.Commit(ctx)
}

// Approve engages a PROPOSED switch. The approver must differ from the requester (also enforced by a table constraint).
func (s *Store) Approve(ctx context.Context, id string, expected int64, a Audit) (*Switch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.lock(ctx, tx, tenant, id, expected)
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
	out, err := scanSwitch(tx.QueryRow(ctx, `UPDATE legal_containment_switches SET status='ENGAGED', approved_by=$3, approved_at=clock_timestamp()
		WHERE switch_id=$1 AND tenant_id=$2 RETURNING `+switchColumns, id, tenant, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, tx, out, "ENGAGED", string(sw.Status), a, nil); err != nil {
		return nil, err
	}
	if err := emit(ctx, tx, EventEngaged, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// Cancel withdraws a PROPOSED switch. An ENGAGED switch is lifted only through Restore.
func (s *Store) Cancel(ctx context.Context, id string, expected int64, a Audit) (*Switch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.lock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusProposed {
		return nil, ErrInvalidState
	}
	out, err := scanSwitch(tx.QueryRow(ctx, `UPDATE legal_containment_switches SET status='CANCELLED' WHERE switch_id=$1 AND tenant_id=$2 RETURNING `+switchColumns, id, tenant))
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, tx, out, "CANCELLED", string(sw.Status), a, nil); err != nil {
		return nil, err
	}
	if err := emit(ctx, tx, EventCancelled, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// Review records the evidence and the independent review that must precede a restore. The reviewer must differ from
// the requester and the approver. A later review replaces an earlier one (both stay in the audit trail).
func (s *Store) Review(ctx context.Context, id string, expected int64, evidenceRef, reviewRef string, a Audit) (*Switch, error) {
	evidenceRef, reviewRef = strings.TrimSpace(evidenceRef), strings.TrimSpace(reviewRef)
	if evidenceRef == "" || reviewRef == "" {
		return nil, coded(400, "validation_failed", "evidence_ref and review_ref are required")
	}
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.lock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusEngaged {
		return nil, ErrInvalidState
	}
	if a.ActorID == sw.RequestedBy || (sw.ApprovedBy != nil && a.ActorID == *sw.ApprovedBy) {
		return nil, ErrNotIndependent
	}
	out, err := scanSwitch(tx.QueryRow(ctx, `UPDATE legal_containment_switches SET evidence_ref=$3, review_ref=$4, reviewed_by=$5, reviewed_at=clock_timestamp()
		WHERE switch_id=$1 AND tenant_id=$2 RETURNING `+switchColumns, id, tenant, evidenceRef, reviewRef, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, tx, out, "REVIEWED", string(sw.Status), a, map[string]string{"evidence_ref": evidenceRef, "review_ref": reviewRef}); err != nil {
		return nil, err
	}
	if err := emit(ctx, tx, EventReviewed, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// Restore lifts an ENGAGED switch. It needs evidence, an independent review and a backlog reconciliation reference on
// record, and an actor who is none of the requester, the approver and the reviewer. Nothing that was refused while the
// switch was engaged is replayed: restoring lifts the block going forward only, and every command meets its normal gates.
func (s *Store) Restore(ctx context.Context, id string, expected int64, reconciliationRef string, a Audit) (*Switch, error) {
	reconciliationRef = strings.TrimSpace(reconciliationRef)
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := s.lock(ctx, tx, tenant, id, expected)
	if err != nil {
		return nil, err
	}
	if sw.Status != StatusEngaged {
		return nil, ErrInvalidState
	}
	if sw.EvidenceRef == nil || sw.ReviewRef == nil || sw.ReviewedBy == nil || reconciliationRef == "" {
		return nil, ErrRestoreRequirements
	}
	if a.ActorID == sw.RequestedBy || (sw.ApprovedBy != nil && a.ActorID == *sw.ApprovedBy) || a.ActorID == *sw.ReviewedBy {
		return nil, ErrNotIndependent
	}
	out, err := scanSwitch(tx.QueryRow(ctx, `UPDATE legal_containment_switches SET status='RESTORED', reconciliation_ref=$3, restored_by=$4, restored_at=clock_timestamp()
		WHERE switch_id=$1 AND tenant_id=$2 RETURNING `+switchColumns, id, tenant, reconciliationRef, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, tx, out, "RESTORED", string(sw.Status), a, map[string]string{"reconciliation_ref": reconciliationRef}); err != nil {
		return nil, err
	}
	if err := emit(ctx, tx, EventRestored, out, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *Store) Get(ctx context.Context, id string) (*Switch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := scanSwitch(tx.QueryRow(ctx, `SELECT `+switchColumns+` FROM legal_containment_switches WHERE switch_id=$1 AND tenant_id=$2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sw, err
}

func (s *Store) List(ctx context.Context, legalEntityID string) ([]Switch, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+switchColumns+` FROM legal_containment_switches WHERE tenant_id=$1 AND legal_entity_id=$2 ORDER BY requested_at DESC, switch_id`, tenant, legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Switch{}
	for rows.Next() {
		sw, err := scanSwitch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sw)
	}
	return out, rows.Err()
}

func (s *Store) History(ctx context.Context, id string) ([]AuditEntry, error) {
	tx, tenant, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT audit_id, switch_id, action, actor_id, correlation_id, from_status, to_status, row_version, detail, at
		FROM legal_containment_audit WHERE switch_id=$1 AND tenant_id=$2 ORDER BY audit_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.AuditID, &e.SwitchID, &e.Action, &e.ActorID, &e.CorrelationID, &e.FromStatus, &e.ToStatus, &e.RowVersion, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
