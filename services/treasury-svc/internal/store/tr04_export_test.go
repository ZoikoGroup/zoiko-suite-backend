package store

import "context"

// FireStaleTimerForTest fires one timer as a sweep that read it at version would. It lets the integration tests
// (package store_test) show the fence ignores a read that is no longer current, a case concurrent sweeps reach only
// by chance.
func (s *PgStore) FireStaleTimerForTest(ctx context.Context, tenantID, timerID string, version int) (string, error) {
	return s.fireStaleTimer(ctx, dueStaleTimer{tenantID: tenantID, timerID: timerID, version: version})
}
