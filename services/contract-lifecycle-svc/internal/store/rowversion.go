package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion carries a caller's optional expected_version down to the
// row lock. The check is made inside the same transaction, under the lock,
// before the change; a context without it leaves every command exactly as it was.
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersion reports the expected_version a caller stated, if any.
func ExpectedVersion(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// checkExpectedVersion refuses with *domain.VersionConflict when the caller
// stated a version and it is not the locked row's current row_version.
func checkExpectedVersion(ctx context.Context, current int64) error {
	if want, ok := ExpectedVersion(ctx); ok && want != current {
		return &domain.VersionConflict{Current: current}
	}
	return nil
}

// currentRowVersion re-reads the aggregate's row_version inside the open
// transaction so a response can carry the version the commit will publish
// (a transition may UPDATE the row more than once). table and idColumn are
// package constants, never caller input.
func currentRowVersion(ctx context.Context, tx pgx.Tx, table, idColumn, id, tenantID string) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `SELECT row_version FROM `+table+` WHERE `+idColumn+` = $1 AND tenant_id = $2`, id, tenantID).Scan(&v)
	return v, err
}

// commitContract publishes the transaction and leaves the contract carrying the
// row_version the commit made visible, so a command's response can return it.
func (s *PgStore) commitContract(ctx context.Context, tx pgx.Tx, c *domain.Contract) error {
	v, err := currentRowVersion(ctx, tx, "contracts", "contract_id", c.ContractID, c.TenantID)
	if err != nil {
		return err
	}
	c.RowVersion = v
	return tx.Commit(ctx)
}
