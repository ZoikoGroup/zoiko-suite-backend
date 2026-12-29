package domain

import "time"

// Tracker TR-04 (SPEC_DEVIATIONS A16, B39; CTO directive ZS-FIN-CTO-002 R2): a published cash position is told it went
// stale when it ages, not only when a calculation already finds it stale. The directive: "Build TR-04 on as_of + 24h,
// persist due time/source/policy version, use durable outbox and version-fenced timers, recompute on
// source/policy/calendar/account changes. Check age synchronously on every command; timers notify, never authorize."
//
// So a timer is a notification schedule only. Every command keeps judging age itself (BalanceEligibleForCommitment,
// CashPositionStale at read); nothing reads a timer to decide whether cash may be used.

// Stale timer states. SCHEDULED waits for its due time; FIRED published cash-position.became-stale; CANCELLED will
// never fire (the snapshot was superseded or is no longer published before it aged).
const (
	StaleTimerScheduled = "SCHEDULED"
	StaleTimerFired     = "FIRED"
	StaleTimerCancelled = "CANCELLED"
)

// CashPositionStalePolicyVersion names the age rule a timer was scheduled under: the interim restriction (directive
// R1/T1: "retain 24 h restrictive guard" until Treasury, CFO and SRE approve per-account risk policy). A timer
// scheduled under another version is recomputed under this one before it fires. Change it whenever
// BankBalanceStalenessThreshold or the rule in BalanceEligibleForCommitment changes.
const CashPositionStalePolicyVersion = "ZS-TR-CTO-001-interim-24h-v1"

// StaleTimerActor is the envelope actor of a timer's became-stale event: no person decided it.
const StaleTimerActor = "system:cash-position-stale-timer"

// Cancellation reasons.
const (
	StaleTimerCancelSuperseded   = "SUPERSEDED"
	StaleTimerCancelNotPublished = "NOT_PUBLISHED"
)

// StaleTimerSchedule is when a published position becomes stale under the current policy: the moment its oldest
// composed bank balance reaches BankBalanceStalenessThreshold (equality is stale, as BalanceEligibleForCommitment
// says). source is that balance's account and as-of time. ok is false when the position composed no balance, so
// nothing in it can age.
func StaleTimerSchedule(lines []CashPositionAccountLine) (sourceAccountID string, sourceAsOf, due time.Time, ok bool) {
	for _, l := range lines {
		if !ok || l.AsOfTimestamp.Before(sourceAsOf) {
			sourceAccountID, sourceAsOf, ok = l.BankAccountID, l.AsOfTimestamp, true
		}
	}
	if !ok {
		return "", time.Time{}, time.Time{}, false
	}
	sourceAsOf = sourceAsOf.UTC()
	return sourceAccountID, sourceAsOf, sourceAsOf.Add(BankBalanceStalenessThreshold), true
}

// CashPositionStaleTimer is a scheduled became-stale notification for one published snapshot.
type CashPositionStaleTimer struct {
	TimerID             string     `json:"timer_id"`
	TenantID            string     `json:"tenant_id"`
	LegalEntityID       string     `json:"legal_entity_id"`
	SnapshotID          string     `json:"snapshot_id"`
	ReportingCurrency   string     `json:"reporting_currency"`
	SourceBankAccountID string     `json:"source_bank_account_id"`
	SourceAsOf          time.Time  `json:"source_as_of"`
	PolicyVersion       string     `json:"policy_version"`
	ThresholdSeconds    int64      `json:"threshold_seconds"`
	DueAt               time.Time  `json:"due_at"`
	TimerVersion        int        `json:"timer_version"`
	Status              string     `json:"status"`
	FiredAt             *time.Time `json:"fired_at,omitempty"`
	CancelledAt         *time.Time `json:"cancelled_at,omitempty"`
	CancelReason        string     `json:"cancel_reason,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
}

// StaleSweepResult counts one sweep pass.
type StaleSweepResult struct {
	Fired     int // became-stale published
	Cancelled int // the snapshot was no longer published
	Rearmed   int // recomputed under the current policy
}
