package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/general-ledger-svc/internal/kernel"
)

// claimCommandKey records the Idempotency-Key a kernel command ran under, in the transaction of the record it creates (tracker
// ID-09). It runs before that insert, so a concurrent request with the same key waits here on the primary key and, once the first
// commits, gets kernel.ErrKeyClaimed with nothing written; the service then replays the winner. If the first rolls back, the
// waiting one claims the key and proceeds.
func claimCommandKey(ctx context.Context, t pgx.Tx, tenant, key, command, entityID, requestHash string) error {
	_, err := t.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
		VALUES ($1::uuid, $2, $3, $4, $5)`, tenant, key, command, entityID, requestHash)
	if pgCode(err) == "23505" {
		return kernel.ErrKeyClaimed
	}
	return err
}

// CommandClaim implements kernel.KeyClaims: the claim of an Idempotency-Key in the tenant, or nil when it is unclaimed.
func (r *KernelRepo) CommandClaim(ctx context.Context, tenant, key string) (*kernel.KeyClaim, error) {
	var c kernel.KeyClaim
	found := true
	err := r.tx(ctx, tenant, func(t pgx.Tx) error {
		e := t.QueryRow(ctx, `SELECT command, account_code, COALESCE(request_hash, '') FROM command_idempotency
			WHERE tenant_id = $1::uuid AND idempotency_key = $2`, tenant, key).Scan(&c.Command, &c.EntityID, &c.RequestHash)
		if errors.Is(e, pgx.ErrNoRows) {
			found = false
			return nil
		}
		return e
	})
	if err != nil {
		return nil, kernelErr(err)
	}
	if !found {
		return nil, nil
	}
	return &c, nil
}
