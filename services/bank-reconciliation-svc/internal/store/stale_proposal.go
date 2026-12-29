package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// requireLiveRunForAutomaticConfirm is the confirm-time guard of BR-17g: an AUTOMATIC proposal can be confirmed
// only while the run that proposed it can still change. A group that isn't automatic has no run and passes.
//
// The run row is locked FOR SHARE before it is judged. A supersede (or certification) holds it FOR UPDATE, so a
// confirm racing one either commits first (and the supersede then retires the run) or waits and finds the run
// already retired. Without the lock the confirm could read "live", the supersede commit, and the confirm land on a
// retired run. The lock is held only to the end of this transaction (a checker's single confirm); the database
// trigger guard_stale_automatic_confirm (migration 000028) is the backstop for any other writer.
//
// Lock order is the same as the rest of the confirm path (line and group rows, then the run), and neither a
// supersede nor a certification takes line or group row locks, so the order cannot cycle.
func requireLiveRunForAutomaticConfirm(ctx context.Context, tx pgx.Tx, tenantID, groupID string) error {
	var runID *string
	err := tx.QueryRow(ctx, `SELECT run_id::text FROM bank_match_groups
		WHERE match_group_id::text = $1 AND tenant_id = $2 AND method = 'AUTOMATIC'`, groupID, tenantID).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && runID == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	var status string
	var successor *string
	err = tx.QueryRow(ctx, `SELECT status, superseded_by_run_id::text FROM reconciliation_runs
		WHERE run_id::text = $1 AND tenant_id = $2 FOR SHARE`, *runID, tenantID).Scan(&status, &successor)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrStaleProposal
	}
	if err != nil {
		return err
	}
	switch domain.ReconciliationRunStatus(status) {
	case domain.RunStatusDraft, domain.RunStatusCertified, domain.RunStatusSuperseded, domain.RunStatusFailed:
		return domain.ErrStaleProposal
	}
	if successor != nil {
		return domain.ErrStaleProposal
	}
	return nil
}
