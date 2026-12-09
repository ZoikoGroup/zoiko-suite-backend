package domain

import "time"

// Withdrawal propagation tracking (console spec §08 "fail-closed propagation").
//
// A withdrawal is only reported CONFIRMED when at least one downstream target has been
// declared and every declared target has acknowledged the effect. No declared targets is
// UNCONFIRMED, never confirmed: nothing has said the withdrawal took effect anywhere.
// The consent receipt is not edited; this is a separate record of what was reported.

const (
	TargetPending      = "PENDING"
	TargetAcknowledged = "ACKNOWLEDGED"
	TargetFailed       = "FAILED"

	ConfirmAck    = "ACK"
	ConfirmFailed = "FAILED"
)

// Propagation states, in addition to PropagationNotApplicable and PropagationUnconfirmed.
const (
	PropagationPending   = "PENDING"
	PropagationException = "EXCEPTION"
	PropagationConfirmed = "CONFIRMED"
)

// PropagationTarget is one downstream system and its latest report.
type PropagationTarget struct {
	TargetID              string     `json:"target_id"`
	ConsentReceiptID      string     `json:"consent_receipt_id"`
	WithdrawalReceiptID   string     `json:"withdrawal_receipt_id"`
	TargetSystemID        string     `json:"target_system_id"`
	Status                string     `json:"status"`
	RequestedAt           time.Time  `json:"requested_at"`
	AckAt                 *time.Time `json:"ack_at"`
	ObservedEffectAt      *time.Time `json:"observed_effect_at"`
	RetryCount            int        `json:"retry_count"`
	ErrorReason           *string    `json:"error_reason"`
	RequestedByPrincipal  string     `json:"requested_by_principal_id"`
	LastReportedPrincipal *string    `json:"last_reported_by_principal_id"`
	LastReportedAt        *time.Time `json:"last_reported_at"`
}

// ComputePropagationState derives the overall state from target counts.
func ComputePropagationState(total, acknowledged, failed int) string {
	switch {
	case total == 0:
		return PropagationUnconfirmed
	case failed > 0:
		return PropagationException
	case acknowledged == total:
		return PropagationConfirmed
	default:
		return PropagationPending
	}
}

// PropagationView is the targets of one withdrawal and the state derived from them.
type PropagationView struct {
	ConsentReceiptID         string              `json:"consent_receipt_id"`
	WithdrawalReceiptID      string              `json:"withdrawal_receipt_id"`
	PropagationCorrelationID string              `json:"propagation_correlation_id"`
	State                    string              `json:"propagation_state"`
	Total                    int                 `json:"targets_total"`
	Acknowledged             int                 `json:"acknowledged"`
	Failed                   int                 `json:"failed"`
	Pending                  int                 `json:"pending"`
	Unresolved               []PropagationTarget `json:"unresolved_targets"`
	Targets                  []PropagationTarget `json:"targets"`
}

// BuildPropagationView assembles the view; targets must belong to one withdrawal.
func BuildPropagationView(consentReceiptID, withdrawalID, correlationID string, targets []PropagationTarget) PropagationView {
	v := PropagationView{ConsentReceiptID: consentReceiptID, WithdrawalReceiptID: withdrawalID,
		PropagationCorrelationID: correlationID, Targets: targets, Total: len(targets), Unresolved: []PropagationTarget{}}
	if v.Targets == nil {
		v.Targets = []PropagationTarget{}
	}
	for _, t := range targets {
		switch t.Status {
		case TargetAcknowledged:
			v.Acknowledged++
			continue
		case TargetFailed:
			v.Failed++
		default:
			v.Pending++
		}
		v.Unresolved = append(v.Unresolved, t)
	}
	v.State = ComputePropagationState(v.Total, v.Acknowledged, v.Failed)
	return v
}

// AddPropagationTargetRequest declares a downstream system.
type AddPropagationTargetRequest struct {
	TargetSystemID string `json:"target_system_id"`
}

// PropagationConfirmationRequest is a downstream system's report. ConsentReceiptID must
// name the consent the withdrawal applies to: a report about another consent version is
// refused so an old confirmation cannot stand in for this one.
type PropagationConfirmationRequest struct {
	ConsentReceiptID string     `json:"consent_receipt_id"`
	Outcome          string     `json:"outcome"`
	ObservedEffectAt *time.Time `json:"observed_effect_at,omitempty"`
	ErrorReason      string     `json:"error_reason,omitempty"`
}

// Errors.
var (
	ErrNotWithdrawn              = errorString("consent has not been withdrawn, so there is nothing to propagate")
	ErrPropagationTargetExists   = errorString("propagation target already declared for this withdrawal")
	ErrPropagationTargetNotFound = errorString("propagation target not found")
	ErrConfirmationStale         = errorString("confirmation does not match this consent, or the effect was observed before the withdrawal")
	ErrAlreadyAcknowledged       = errorString("target has already acknowledged; an acknowledgement is not downgraded")
)

// ConsentHistoryEvent is one fact in a consent's life, assembled from the append-only
// receipts and the propagation targets. It is a read model, not a separate store.
type ConsentHistoryEvent struct {
	EventType string         `json:"event_type"`
	At        time.Time      `json:"occurred_at"`
	Actor     string         `json:"actor_principal_id"`
	Detail    map[string]any `json:"detail"`
}

// ConsentHistory is the ordered history of one consent receipt. Propagation targets keep
// only their latest report, so a target that failed and was then acknowledged shows the
// acknowledgement and a retry count, not each earlier attempt.
type ConsentHistory struct {
	ConsentReceiptID string                `json:"consent_receipt_id"`
	Events           []ConsentHistoryEvent `json:"events"`
	Note             string                `json:"note"`
}
