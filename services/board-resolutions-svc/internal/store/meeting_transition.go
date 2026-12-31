package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// MeetingTransitionStore is the meeting state machine's persistence. PgStore implements it.
type MeetingTransitionStore interface {
	// TransitionMeeting applies action to the meeting under a row lock, re-checking the status it finds, and appends
	// the history row in the same transaction. Illegal moves return ErrMeetingTransitionNotAllowed.
	TransitionMeeting(ctx context.Context, id string, action domain.MeetingAction, actorID string, req domain.MeetingTransitionRequest) (*domain.BoardMeeting, error)
	ListMeetingTransitions(ctx context.Context, id string) ([]domain.MeetingTransition, error)
}

func (s *PgStore) TransitionMeeting(ctx context.Context, id string, action domain.MeetingAction, actorID string, req domain.MeetingTransitionRequest) (*domain.BoardMeeting, error) {
	if err := req.Validate(action); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}

	var current string
	var rowVersion int64
	err = tx.QueryRow(ctx,
		`SELECT status, row_version FROM board_meetings WHERE meeting_id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenantID,
	).Scan(&current, &rowVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrMeetingNotFound
		}
		return nil, mapPgError(err)
	}
	// Optional optimistic concurrency: checked under the row lock, before the transition is evaluated or applied.
	if err := domain.CheckExpectedVersion(ctx, rowVersion); err != nil {
		return nil, err
	}
	from := domain.MeetingStatus(current)
	to, err := action.Next(from)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	reason := strings.TrimSpace(req.Reason)
	if action == domain.MeetingActionComplete && strings.TrimSpace(req.MinutesSummary) != "" {
		_, err = tx.Exec(ctx,
			`UPDATE board_meetings SET status=$1, minutes_summary=$2, updated_at=$3 WHERE meeting_id=$4 AND tenant_id=$5`,
			string(to), strings.TrimSpace(req.MinutesSummary), now, id, tenantID)
	} else {
		_, err = tx.Exec(ctx,
			`UPDATE board_meetings SET status=$1, updated_at=$2 WHERE meeting_id=$3 AND tenant_id=$4`,
			string(to), now, id, tenantID)
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	var reasonArg any
	if reason != "" {
		reasonArg = reason
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO board_meeting_transitions
			(transition_id, tenant_id, meeting_id, from_status, to_status, action, reason, actor_id, occurred_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		"mtr-"+uuid.New().String(), tenantID, id, string(from), string(to), string(action), reasonArg, actorID, now)
	if err != nil {
		return nil, mapPgError(err)
	}

	var m domain.BoardMeeting
	var status string
	err = tx.QueryRow(ctx, `SELECT `+meetingColumns+` FROM board_meetings WHERE meeting_id = $1 AND tenant_id = $2`, id, tenantID).Scan(
		&m.MeetingID, &m.TenantID, &m.LegalEntityID, &m.Title, &m.ScheduledAt, &m.Location, &status,
		&m.MinutesSummary, &m.EffectiveFrom, &m.EffectiveTo, &m.CreatedBy, &m.CreatedAt, &m.UpdatedAt, &m.RowVersion)
	if err != nil {
		return nil, mapPgError(err)
	}
	m.Status = domain.MeetingStatus(status)
	if err := s.commit(ctx, tx, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *PgStore) ListMeetingTransitions(ctx context.Context, id string) ([]domain.MeetingTransition, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM board_meetings WHERE meeting_id=$1 AND tenant_id=$2)`, id, tenantID).Scan(&exists); err != nil {
		return nil, mapPgError(err)
	}
	if !exists {
		return nil, domain.ErrMeetingNotFound
	}
	rows, err := tx.Query(ctx, `
		SELECT transition_id, meeting_id, from_status, to_status, action, COALESCE(reason,''), actor_id, occurred_at
		FROM board_meeting_transitions WHERE meeting_id=$1 AND tenant_id=$2
		ORDER BY occurred_at, transition_id`, id, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.MeetingTransition{}
	for rows.Next() {
		var t domain.MeetingTransition
		var from, to, action string
		if err := rows.Scan(&t.TransitionID, &t.MeetingID, &from, &to, &action, &t.Reason, &t.ActorID, &t.OccurredAt); err != nil {
			return nil, err
		}
		t.FromStatus, t.ToStatus, t.Action = domain.MeetingStatus(from), domain.MeetingStatus(to), domain.MeetingAction(action)
		out = append(out, t)
	}
	return out, rows.Err()
}
