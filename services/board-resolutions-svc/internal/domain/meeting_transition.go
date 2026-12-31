package domain

import (
	"errors"
	"strings"
	"time"
)

// MeetingStatusCompleted is a meeting that was held and closed. It is terminal, like CANCELLED.
const MeetingStatusCompleted MeetingStatus = "COMPLETED"

var (
	// ErrMeetingTransitionNotAllowed: the meeting's current status does not permit the action (for example starting a
	// cancelled meeting, or completing one that never started).
	ErrMeetingTransitionNotAllowed = errors.New("meeting status does not allow this action")
	// ErrMeetingReasonRequired: cancelling a meeting always records why.
	ErrMeetingReasonRequired = errors.New("a reason is required to cancel a meeting")
	// ErrMeetingClosed: a cancelled or completed meeting takes no new resolutions.
	ErrMeetingClosed = errors.New("meeting is cancelled or completed and takes no new resolutions")
)

// MeetingAction is a command that moves a meeting from one status to another.
type MeetingAction string

const (
	MeetingActionStart    MeetingAction = "START"
	MeetingActionAdjourn  MeetingAction = "ADJOURN"
	MeetingActionResume   MeetingAction = "RESUME"
	MeetingActionCancel   MeetingAction = "CANCEL"
	MeetingActionComplete MeetingAction = "COMPLETE"
)

// meetingTransitions is the whole state machine: action -> allowed current statuses -> resulting status.
var meetingTransitions = map[MeetingAction]struct {
	From []MeetingStatus
	To   MeetingStatus
}{
	MeetingActionStart:    {[]MeetingStatus{MeetingStatusScheduled}, MeetingStatusInProgress},
	MeetingActionAdjourn:  {[]MeetingStatus{MeetingStatusInProgress}, MeetingStatusAdjourned},
	MeetingActionResume:   {[]MeetingStatus{MeetingStatusAdjourned}, MeetingStatusInProgress},
	MeetingActionCancel:   {[]MeetingStatus{MeetingStatusScheduled, MeetingStatusAdjourned}, MeetingStatusCancelled},
	MeetingActionComplete: {[]MeetingStatus{MeetingStatusInProgress}, MeetingStatusCompleted},
}

// Next returns the status the action leads to from the current one, or ErrMeetingTransitionNotAllowed.
func (a MeetingAction) Next(current MeetingStatus) (MeetingStatus, error) {
	t, ok := meetingTransitions[a]
	if !ok {
		return "", ErrMeetingTransitionNotAllowed
	}
	for _, f := range t.From {
		if f == current {
			return t.To, nil
		}
	}
	return "", ErrMeetingTransitionNotAllowed
}

// IsClosed reports whether the meeting can take no further resolutions.
func (s MeetingStatus) IsClosed() bool {
	return s == MeetingStatusCancelled || s == MeetingStatusCompleted
}

// MeetingTransitionRequest is the body of every meeting action. Reason is required for CANCEL and optional otherwise;
// MinutesSummary is only read by COMPLETE.
type MeetingTransitionRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Reason          string `json:"reason,omitempty"`
	MinutesSummary  string `json:"minutes_summary,omitempty"`
}

// Validate checks the request against the action.
func (r MeetingTransitionRequest) Validate(a MeetingAction) error {
	if a == MeetingActionCancel && strings.TrimSpace(r.Reason) == "" {
		return ErrMeetingReasonRequired
	}
	return nil
}

// MeetingTransition is one row of a meeting's append-only history.
type MeetingTransition struct {
	TransitionID string        `json:"transition_id"`
	MeetingID    string        `json:"meeting_id"`
	FromStatus   MeetingStatus `json:"from_status"`
	ToStatus     MeetingStatus `json:"to_status"`
	Action       MeetingAction `json:"action"`
	Reason       string        `json:"reason,omitempty"`
	ActorID      string        `json:"actor_id"`
	OccurredAt   time.Time     `json:"occurred_at"`
}
