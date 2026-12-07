package domain

import (
	"fmt"
	"time"
)

// NotificationKind is the fixed vocabulary of notices this service raises.
type NotificationKind string

const (
	NotifyHandoffRejected NotificationKind = "HANDOFF_REJECTED"
	NotifyLeaveEscalation NotificationKind = "LEAVE_ESCALATION"
)

type NotificationStatus string

const (
	NotificationPending NotificationStatus = "PENDING"
	NotificationSent    NotificationStatus = "SENT"
	NotificationFailed  NotificationStatus = "FAILED"
)

// Notification is one notice owed to one person. It holds identifiers, codes and
// dates only: no name, reason or finding.
type Notification struct {
	NotificationID       string
	TenantID             string
	LegalEntityID        string
	Kind                 NotificationKind
	Key                  string // one notice per cause
	RecipientPrincipalID string
	Subject              string
	Body                 string
	SourceRef            string
	CorrelationID        string
	Attempts             int
}

// ShortRef is the first eight characters of an id, as the console shows it.
func ShortRef(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// HandoffRejectedNotice is what the person who asked for a handoff is told when
// Payroll rejects it. The reason is the fixed code, never free text.
func HandoffRejectedNotice(h Handoff, correlationID string) Notification {
	return Notification{
		TenantID: h.TenantID, LegalEntityID: h.LegalEntityID, Kind: NotifyHandoffRejected,
		Key:                  fmt.Sprintf("handoff-rejected:%s:%d", h.HandoffID, h.Attempts),
		RecipientPrincipalID: h.RequestedBy,
		Subject:              "Payroll rejected an HR handoff",
		Body: fmt.Sprintf("Payroll rejected the handoff for action %s (attempt %d). Reason code: %s. "+
			"The HR action is still completed. Open the HR console to review it and send it again.",
			ShortRef(h.ActionID), h.Attempts, reasonOrNone(h.ReasonCode)),
		SourceRef: h.HandoffID, CorrelationID: correlationID,
	}
}

func reasonOrNone(c *string) string {
	if c == nil || *c == "" {
		return "NONE"
	}
	return *c
}

// LeaveEscalationNotice is what the configured HR contact is told about a leave
// request that is still undecided shortly before it starts.
func LeaveEscalationNotice(a Action, recipient string, start time.Time, workingDays int) Notification {
	return Notification{
		TenantID: a.TenantID, LegalEntityID: a.LegalEntityID, Kind: NotifyLeaveEscalation,
		Key:                  "leave-escalation:" + a.ActionID,
		RecipientPrincipalID: recipient,
		Subject:              "A leave request has not been decided",
		Body: fmt.Sprintf("Leave request %s starts on %s and has not been decided (escalated at %d working days before it starts). "+
			"Open the HR console to review it.", ShortRef(a.SourceRef), start.Format("2006-01-02"), workingDays),
		SourceRef: a.ActionID, CorrelationID: "leave-escalation:" + a.ActionID,
	}
}

// WorkingDaysUntil counts the working days (Monday to Friday) after today up to
// and including start, both read as calendar dates in tz. A start that is today
// or already past is 0. Public holidays and regional weekends are NOT known here;
// a request that starts the day after a holiday is escalated one day later than a
// holiday-aware rule would.
func WorkingDaysUntil(now, start time.Time, tz string) int {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	n, s := now.In(loc), start.In(loc)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	end := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)
	days := 0
	for d := today.AddDate(0, 0, 1); !d.After(end); d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			days++
		}
	}
	return days
}
