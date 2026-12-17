package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/identity-envelope/decisionledger"
)

// Collapsing repeated refusals (000051, 16 Dec 2026, Governance Log walkthrough
// step 11): one person without access produced ~59 ledger records in 15
// minutes, one per refused internal call. Identical DENYs — same tenant,
// principal, action and legal entity — inside one time bucket are relayed as
// ONE ledger record that counts them. Doc 05 §6.4 still holds: every check is
// in access_decision_log (retrievable, with its full context), and the ledger
// record keeps the first decision's context plus the attempt count, the last
// attempt's time and the last decision's id.

// collapseGrace keeps a bucket's record in the outbox a little past the bucket's
// end, so a refusal decided just before the end but committed just after still
// joins it.
const collapseGrace = 30 * time.Second

// SetDenyCollapseWindow turns collapsing on with buckets of w (0 = off: every
// DENY is its own ledger record, the behaviour before 000051).
func (s *PgStore) SetDenyCollapseWindow(w time.Duration) {
	s.denyCollapse = w
}

// The first refusal of a bucket inserts the row and holds it to the bucket's
// end; each later one updates it while it is still waiting (never once the
// relay has claimed it: attempts = 0).
const enqueueCollapsedSQL = `
INSERT INTO decision_log_outbox (decision_id, tenant_id, record, next_attempt_at, collapse_key)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (collapse_key) WHERE collapse_key IS NOT NULL DO UPDATE SET record =
    jsonb_set(jsonb_set(jsonb_set(jsonb_set(decision_log_outbox.record,
        '{evaluation_context,attempts}',
        to_jsonb(COALESCE((decision_log_outbox.record #>> '{evaluation_context,attempts}')::int, 1) + 1)),
        '{evaluation_context,last_attempt_at}', to_jsonb($6::timestamptz)),
        '{evaluation_context,last_access_decision_id}', to_jsonb($1::text)),
        '{title}', to_jsonb($7::text || ' (' ||
            (COALESCE((decision_log_outbox.record #>> '{evaluation_context,attempts}')::int, 1) + 1)::text || ' attempts)'))
WHERE decision_log_outbox.delivered_at IS NULL
  AND decision_log_outbox.parked_at IS NULL
  AND decision_log_outbox.attempts = 0`

// enqueueCollapsed queues rec (a DENY about principalID) under its bucket's
// collapse key, in tx — the decision's own transaction, like Enqueue.
func enqueueCollapsed(ctx context.Context, tx pgx.Tx, rec decisionledger.Record, principalID string, window time.Duration) error {
	if err := rec.Normalize(); err != nil {
		return err
	}
	start := rec.DecidedAt.UTC().Truncate(window)
	key := strings.Join([]string{rec.TenantID, principalID, rec.ActionType, rec.LegalEntityID, start.Format(time.RFC3339)}, "|")
	title := rec.Title
	if rec.EvaluationContext == nil {
		rec.EvaluationContext = map[string]any{}
	}
	rec.EvaluationContext["attempts"] = 1
	rec.EvaluationContext["collapse_window"] = window.String()
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("decision ledger: marshal record: %w", err)
	}
	if _, err := tx.Exec(ctx, enqueueCollapsedSQL, rec.DecisionID, rec.TenantID, body,
		start.Add(window+collapseGrace), key, rec.DecidedAt, title); err != nil {
		return fmt.Errorf("decision ledger: enqueue collapsed %s: %w", rec.DecisionID, err)
	}
	return nil
}
