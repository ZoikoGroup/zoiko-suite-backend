package domain

// Tracker TR-05b3 (SPEC_DEVIATIONS B51): the posting resumer's rules.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestTR05b3_WhatIsOutstanding(t *testing.T) {
	at := time.Now()
	for _, c := range []struct {
		status  string
		cross   bool
		settled *time.Time
		want    bool
	}{
		{TransferSubmitted, true, &at, true},
		{TransferLedgerPosted, true, &at, true},
		{TransferIntercompanyPaired, true, &at, true},
		{TransferCompleted, true, &at, false},
		{TransferReturned, true, &at, false},
		{TransferAuthorized, true, &at, false},
		{TransferSubmitted, false, &at, false},
		{TransferSubmitted, true, nil, false},
	} {
		if got := PostingOutstanding(&TreasuryTransfer{Status: c.status, IsCrossEntity: c.cross, SettledAt: c.settled}); got != c.want {
			t.Errorf("%s cross %v settled %v: %v", c.status, c.cross, c.settled != nil, got)
		}
	}
	if PostingOutstanding(nil) {
		t.Fatal("nil is outstanding")
	}
}

func TestTR05b3_OnlyOutagesAreRetried(t *testing.T) {
	retried := map[string]bool{PendingGLUnavailable: true, PendingICUnavailable: true, PendingPeriodUnavailable: true, PendingWorkloadIdentityUnavailable: true}
	for _, r := range []string{PendingBreakdownMissing, PendingFeeBearerUnsupported, PendingFeeWithoutJournal, PendingNoOriginalJournal,
		PendingOriginalUnrecognised, PendingPeriodClosed, PendingPeriodUnavailable, PendingMappingMissing, PendingGLRefused, PendingGLUnavailable,
		PendingICRefused, PendingICUnavailable, PendingWorkloadIdentityRefused, PendingWorkloadIdentityUnavailable, ""} {
		if ReturnPendingRetryable(r) != retried[r] {
			t.Errorf("%q: %v", r, ReturnPendingRetryable(r))
		}
	}
}

func TestTR05b3_WhatStoppedAnAttempt(t *testing.T) {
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
		{errors.New("connection refused"), "unavailable", true},
	} {
		code, retryable := ClassifyResume(fmt.Errorf("wrapped: %w", c.err))
		if code != c.code || retryable != c.retryable {
			t.Errorf("%v: %s %v", c.err, code, retryable)
		}
	}
}

func TestTR05b3_TheRetryDelay(t *testing.T) {
	base, max := time.Minute, time.Hour
	for _, c := range []struct {
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{1, 0, 30 * time.Second},
		{0, 0, 30 * time.Second},
		{-3, 0, 30 * time.Second},
		{1, 0.5, 45 * time.Second},
		{2, 0, time.Minute},
		{3, 0, 2 * time.Minute},
		{6, 0, 16 * time.Minute},
		{7, 0, 30 * time.Minute}, // 64m capped at 60m
		{8, 0.5, 45 * time.Minute},
		{1000, 0, 30 * time.Minute},
		{1, -1, 30 * time.Second},
	} {
		if got := PostingRetryDelay(c.attempt, base, max, c.jitter); got != c.want {
			t.Errorf("attempt %d jitter %v: %s, want %s", c.attempt, c.jitter, got, c.want)
		}
	}
	// Jitter of 1 stays just under the cap.
	if got := PostingRetryDelay(1000, base, max, 1); got >= max || got < max-10*time.Millisecond {
		t.Fatalf("jitter 1: %s", got)
	}
}

func TestTR05b3_WhoIsAccountable(t *testing.T) {
	for _, c := range []struct {
		actor, accountable, want string
	}{
		{"controller-1", "", "controller-1"},
		{PostingResumerActor, "controller-1", "controller-1"},
		{PostingResumerActor, "", ""},
		{"system:other", "", ""},
	} {
		if got := (ReturnCorrectionOutcome{ActorPrincipalID: c.actor, AccountableActorID: c.accountable}).Accountable(); got != c.want {
			t.Errorf("%q / %q: %q", c.actor, c.accountable, got)
		}
	}
	if !IsSystemActor(PostingResumerActor) || IsSystemActor("controller-1") || IsSystemActor("my-system:x") {
		t.Fatal("system actors")
	}
}
