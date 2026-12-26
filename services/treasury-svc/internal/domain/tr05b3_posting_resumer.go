package domain

// Tracker TR-05b3 (CTO directive ZS-FIN-CTO-003 Q12, ZS-FIN-CTO-002 T8; SPEC_DEVIATIONS B51; migration 000038): treasury
// resumes, as its own workload, a settled cross-entity transfer's held journal and pair, and retries a return correction
// left pending on an outage. It alerts once when a transfer stays outstanding past TREASURY_POSTING_OVERDUE_AFTER.
//
// The resumer presses nothing a person has not already decided: a transfer's posting carries out what its maker,
// checker, authorizer and executor authorized (its lineage, B50); a return's retry repeats the correction its last
// person ran, in that person's name, after checking they may still run it. Nothing here authorizes anything.

import (
	"context"
	"errors"
	"strings"
	"time"
)

// The kinds of work in treasury_posting_work.
const (
	PostingWorkTransfer = "TRANSFER_POSTING"
	PostingWorkReturn   = "RETURN_CORRECTION"
)

// The states of a piece of work: PENDING (the resumer works it when due), WAITING (a return that needs a person; the
// resumer leaves it), DONE (nothing left).
const (
	PostingWorkPending = "PENDING"
	PostingWorkWaiting = "WAITING"
	PostingWorkDone    = "DONE"
)

// PostingResumerActor is the actor recorded for what the resumer does: the transfer's ledger-posted / intercompany-paired
// events and a retried correction's correction_attempted_by. Never forwarded as a principal: the resumer acts only for a
// tenant on treasury's workload.
const PostingResumerActor = "system:treasury-svc:posting-resumer"

// SystemActorPrefix marks an actor that is treasury itself, not a person (migration 000038 keys on it).
const SystemActorPrefix = "system:"

// IsSystemActor reports whether actor is treasury itself.
func IsSystemActor(actor string) bool { return strings.HasPrefix(actor, SystemActorPrefix) }

var (
	// ErrResumeNeedsWorkload: the tenant still forwards a person's principal (TREASURY_WORKLOAD_FORWARD_TENANTS, or the
	// switch off). The resumer has no person to forward, so it does nothing there; Execute / correct still work.
	ErrResumeNeedsWorkload = errors.New("the tenant still forwards a person's principal; the posting resumer acts only as treasury's workload")
	// ErrNoAccountableActor: a pending return names no person whose correction could be retried.
	ErrNoAccountableActor = errors.New("the return correction names no accountable person to retry it for")
	// ErrPostingNotCompleted: the transfer's steps ran without error and it is still not COMPLETED.
	ErrPostingNotCompleted = errors.New("the transfer's posting is not completed")
	// ErrCrossEntityClassificationMismatch: the transfer's cross-entity flag disagrees with its accounts' entities.
	ErrCrossEntityClassificationMismatch = errors.New("the transfer's cross-entity classification does not match its accounts' legal entities")
)

// PostingOutstanding reports whether a transfer's posting is left to do: settled, cross-entity and not yet COMPLETED.
// Kept equal to sync_transfer_posting_work (migration 000038; a test compares them).
func PostingOutstanding(t *TreasuryTransfer) bool {
	if t == nil || !t.IsCrossEntity || t.SettledAt == nil {
		return false
	}
	switch t.Status {
	case TransferSubmitted, TransferLedgerPosted, TransferIntercompanyPaired:
		return true
	}
	return false
}

// ReturnPendingRetryable reports whether a return pending for reason is retried by the resumer: the other service, the
// period service or treasury's workload envelope did not answer. Every other reason needs a person. Kept equal to
// treasury_return_reason_retryable (migration 000038; a test compares them).
func ReturnPendingRetryable(reason string) bool {
	switch reason {
	case PendingGLUnavailable, PendingICUnavailable, PendingPeriodUnavailable, PendingWorkloadIdentityUnavailable:
		return true
	}
	return false
}

// PostingWorkKey names a piece of work.
type PostingWorkKey struct {
	TenantID  string
	Kind      string
	SubjectID string
}

// PostingWork is a row of treasury_posting_work.
type PostingWork struct {
	PostingWorkKey
	TransferID       string
	State            string
	DueSince         time.Time
	NextAttemptAt    time.Time
	Attempts         int
	LeaseOwner       string
	LeaseExpiresAt   *time.Time
	ClaimedAt        *time.Time
	NudgedAt         *time.Time
	LastAttemptAt    *time.Time
	LastOutcome      string
	LastDetail       string
	AccountableActor string
	OverdueAlertedAt *time.Time
}

// PostingWorkFinish is how one attempt ended: its outcome code, a detail, when to try again (from now; ignored once the
// subject is DONE, and overridden by a nudge that arrived during the attempt) and whether the work now waits for a
// person.
type PostingWorkFinish struct {
	Outcome string
	Detail  string
	Delay   time.Duration
	Wait    bool
}

// OverduePosting is a transfer alerted overdue by one pass.
type OverduePosting struct {
	TenantID     string
	TransferID   string
	Status       string
	DueSince     time.Time
	Attempts     int
	LastOutcome  string
	OverdueAfter time.Duration
}

// The outcome codes of an attempt (last_outcome, and the resumer's metric label). A bounded set.
const (
	ResumeCompleted  = "completed"
	ResumeReconciled = "reconciled"
	ResumeUnknown    = "unavailable"
)

// ClassifyResume names what stopped an attempt and whether it is an outage (retried with backoff) or held on something a
// person or another service must provide (retried at the longest interval, so a fix is picked up without a person
// pressing anything). An error not known here is an outage: it never parks work for good.
func ClassifyResume(err error) (code string, retryable bool) {
	for _, c := range []struct {
		err       error
		code      string
		retryable bool
	}{
		{ErrResumeNeedsWorkload, "forwarding_tenant", false},
		{ErrNoAccountableActor, "no_accountable_actor", false},
		{ErrAuthorizationDenied, "accountable_actor_not_authorized", false},
		{ErrBankValueDateRequired, "bank_value_date_required", false},
		{ErrLegValueDatesDiffer, "leg_value_dates_differ", false},
		{ErrAccountingPeriodNotOpen, "accounting_period_not_open", false},
		{ErrTransferLedgerRefused, "ledger_refused", false},
		{ErrTransferIntercompanyRefused, "intercompany_refused", false},
		{ErrWorkloadIdentityRefused, "workload_identity_refused", false},
		{ErrTransferLineageInvalid, "transfer_lineage_invalid", false},
		{ErrCrossEntityClassificationMismatch, "cross_entity_classification_mismatch", false},
		{ErrPostingNotCompleted, "not_completed", false},
		{ErrTransferNotFound, "transfer_not_found", false},
		{ErrTransferReturnNotFound, "return_not_found", false},
		{ErrBankAccountNotFound, "bank_account_not_found", false},
		{ErrWorkloadIdentityUnavailable, "workload_identity_unavailable", true},
		{ErrAccountingPeriodUnavailable, "accounting_period_unavailable", true},
		{ErrAuthzServiceUnavailable, "authz_unavailable", true},
		{ErrIntercompanyServiceUnavailable, "intercompany_unavailable", true},
		{ErrStoreUnavailable, "store_unavailable", true},
		{ErrInvalidTransferTransition, "moved_meanwhile", true},
		{context.DeadlineExceeded, "timeout", true},
	} {
		if errors.Is(err, c.err) {
			return c.code, c.retryable
		}
	}
	return ResumeUnknown, true
}

// PostingRetryDelay is how long after its attempt-th failed attempt (1 for the first) an outage is tried again:
// base doubled each attempt, capped at max, then spread over its upper half by jitter (0 <= jitter < 1) so instances
// and tenants recovering from one outage do not all come back at once.
func PostingRetryDelay(attempt int, base, max time.Duration, jitter float64) time.Duration {
	d := base // attempt 1 and anything below it
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	if jitter < 0 {
		jitter = 0
	}
	if jitter >= 1 {
		jitter = 0.999999
	}
	half := d / 2
	return half + time.Duration(float64(d-half)*jitter)
}
