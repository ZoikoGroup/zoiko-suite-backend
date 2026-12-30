package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

// PublishCashPositionTxForTest runs only the publish UPDATE, without PublishCashPositionSnapshot's checks first, so the
// integration tests (package store_test) can show the UPDATE itself never publishes a partial position.
func (s *PgStore) PublishCashPositionTxForTest(ctx context.Context, tenantID, snapshotID, actor string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var snap domain.CashPositionSnapshot
		return s.publishCashPositionTx(ctx, tx, tenantID, snapshotID, actor, &snap)
	})
}
