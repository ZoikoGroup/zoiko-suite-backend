package containment

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// emit is a no-op in this service: board-resolutions-svc has no transactional outbox (it publishes after commit through
// its Publisher). The HTTP handler publishes the event once the change has committed, and the append-only
// legal_containment_audit row written in the same transaction is the durable record.
func emit(_ context.Context, _ pgx.Tx, _ string, _ *Switch, _ Audit) error { return nil }
