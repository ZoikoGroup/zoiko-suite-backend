//go:build integration

package store_test

// Tracker PY-02 (BNK-06 invariant 14, negative paths 23 and 24): the default send path puts an attempt in flight by
// compare-and-set before the provider is called, as the unprivileged application role.

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

func TestLegacySend_ConcurrentSubmitsHaveOneSender(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := newBound(t, st, tenant)
	ctx := tctx(tenant)

	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPrepared, "maker")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrInvalidTransition):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, won, "exactly one caller may send")
	require.Equal(t, 7, refused)

	cur, err := st.FindAttempt(ctx, a.AttemptID)
	require.NoError(t, err)
	require.Equal(t, domain.StatusSubmitting, cur.Status, "the attempt is durably in flight before the provider answers")

	// The holder records the outcome from SUBMITTING; nothing else can put it in flight again.
	sub, err := st.MarkSubmitted(ctx, a.AttemptID, "PRV-9", "resp-9", "maker", "corr")
	require.NoError(t, err)
	require.Equal(t, domain.StatusSubmitted, sub.Status)
	_, err = st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPrepared, "maker")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	_, err = st.BeginLegacySend(ctx, a.AttemptID, domain.StatusSubmitted, "maker")
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "SUBMITTED is not a status a send can start from")
}

// A process that dies after claiming and before recording the outcome leaves a durable SUBMITTING row: it is never PREPARED again
// (so never resent blindly); the sweeper releases it to PENDING_UNKNOWN, and only then can one retry claim it.
func TestLegacySend_ACrashedSendIsReleasedToPendingUnknownNotResent(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := newBound(t, st, tenant)
	ctx := tctx(tenant)
	_, err := st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPrepared, "maker")
	require.NoError(t, err)
	// ... the process dies here.
	_, err = st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPrepared, "maker")
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "a crashed send is not sendable again")

	_, err = testPool.Exec(ctx, `UPDATE payment_initiation_attempts SET in_flight_since = now() - interval '10 minutes' WHERE attempt_id = $1`, a.AttemptID)
	require.NoError(t, err)
	n, err := st.SweepStale(ctx, time.Now().Add(-2*time.Minute), "legacy-sweeper")
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 1)
	cur, err := st.FindAttempt(ctx, a.AttemptID)
	require.NoError(t, err)
	require.Equal(t, domain.StatusPendingUnknown, cur.Status)

	_, err = st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPendingUnknown, "maker")
	require.NoError(t, err, "one retry may claim it")
	_, err = st.BeginLegacySend(ctx, a.AttemptID, domain.StatusPendingUnknown, "maker")
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "and only one")
}
