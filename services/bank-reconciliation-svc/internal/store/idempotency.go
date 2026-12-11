package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13 (migration 000033): the durable Idempotency-Key record, written in the command's own transaction.
//
//   - claim: INSERT ... ON CONFLICT DO NOTHING on (tenant, principal, route template, key). If another transaction
//     holds the key, the INSERT waits for it to end, then the row is read: the same request replays the stored
//     result, a different one is a conflict. If that transaction rolled back, this one takes the key.
//   - complete: the result (HTTP status and body) is written before COMMIT. A claim without a result is never
//     committed, so no key is ever "in flight" after a crash.
//
// Called from withRLSResult, which every replay-capable command uses.

// claimCommand records the claim. It returns a replay when the key already completed with the same request.
func claimCommand(ctx context.Context, tx pgx.Tx, tenantID string, c domain.IdempotencyClaim, useArchive bool) (*domain.IdempotentReplay, error) {
	if useArchive {
		// CTO directive D7: a key whose hot row is gone is answered from the archive, never executed again.
		rec, err := lookupArchive(ctx, tx, tenantID, c)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			if rec.RequestHash != c.RequestHash {
				return nil, domain.ErrIdempotencyKeyConflict
			}
			if rec.BodyExpired {
				return nil, domain.ErrIdempotencyResultExpired
			}
			return &domain.IdempotentReplay{Status: rec.Status, Body: rec.Body}, nil
		}
	}
	checks, err := json.Marshal(c.Authz.Snapshot())
	if err != nil {
		return nil, err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash, authz_checks)
		VALUES ($1::uuid, $2, $3, $4, $5, $6::jsonb)
		ON CONFLICT (tenant_id, principal_id, route_template, idempotency_key) DO NOTHING`,
		tenantID, c.PrincipalID, c.RouteTemplate, c.Key, c.RequestHash, string(checks))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 1 {
		return nil, nil // this transaction holds the key
	}
	rec, err := lookupCommand(ctx, tx, tenantID, c)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errors.New("idempotency claim conflicted but the stored record is missing")
	}
	if rec.RequestHash != c.RequestHash {
		return nil, domain.ErrIdempotencyKeyConflict
	}
	return &domain.IdempotentReplay{Status: rec.Status, Body: rec.Body}, nil
}

func lookupCommand(ctx context.Context, tx pgx.Tx, tenantID string, c domain.IdempotencyClaim) (*domain.CommandRecord, error) {
	var rec domain.CommandRecord
	var status *int
	var body *string
	var checks []byte
	err := tx.QueryRow(ctx, `
		SELECT request_hash, result_status, result_body, authz_checks FROM command_idempotency
		WHERE tenant_id = $1::uuid AND principal_id = $2 AND route_template = $3 AND idempotency_key = $4`,
		tenantID, c.PrincipalID, c.RouteTemplate, c.Key).Scan(&rec.RequestHash, &status, &body, &checks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if status == nil || body == nil {
		return nil, errors.New("idempotency record has no result: a claim must never commit without one")
	}
	rec.Status, rec.Body = *status, []byte(*body)
	if checks != nil {
		if err := json.Unmarshal(checks, &rec.AuthzChecks); err != nil {
			return nil, fmt.Errorf("idempotency: decode the recorded authorization checks: %w", err)
		}
		if rec.AuthzChecks == nil {
			rec.AuthzChecks = []domain.AuthzCheck{}
		}
	}
	return &rec, nil
}

// LookupCommand is the HTTP layer's cheap pre-check, ahead of any other work (ZS-API-001 §5: idempotency is
// evaluated before side effects): the completed record for this claim, or nil.
func (s *PgStore) LookupCommand(ctx context.Context, tenantID string, c domain.IdempotencyClaim) (*domain.CommandRecord, error) {
	var rec *domain.CommandRecord
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		rec, err = lookupCommand(ctx, tx, tenantID, c)
		if err == nil && rec == nil && s.archiveLookup {
			rec, err = lookupArchive(ctx, tx, tenantID, c)
		}
		return err
	})
	return rec, err
}

func completeCommand(ctx context.Context, tx pgx.Tx, tenantID string, c domain.IdempotencyClaim, status int, result any) error {
	if result == nil {
		return errors.New("a command that claimed an Idempotency-Key produced no result to store")
	}
	body, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("idempotency: encode the result: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE command_idempotency SET result_status = $5, result_body = $6
		WHERE tenant_id = $1::uuid AND principal_id = $2 AND route_template = $3 AND idempotency_key = $4`,
		tenantID, c.PrincipalID, c.RouteTemplate, c.Key, status, string(body))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("idempotency claim vanished before its result was recorded")
	}
	return nil
}

// RecordCommandResult stores the result of a batch command whose work was done in many transactions (auto-match):
// the claim and its result are written together in one transaction, so the key is never in flight. If a concurrent
// twin of the same batch recorded first, its stored result is returned as a replay (the same request) and this one is
// discarded; a different request under the key is ErrIdempotencyKeyConflict.
func (s *PgStore) RecordCommandResult(ctx context.Context, tenantID string, c domain.IdempotencyClaim, status int, result any) error {
	return mapPgError(s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		replay, err := claimCommand(ctx, tx, tenantID, c, s.archiveLookup)
		if err != nil {
			return err
		}
		if replay != nil {
			return replay
		}
		return completeCommand(ctx, tx, tenantID, c, status, result)
	}))
}

// withRLSResult is withRLS for a replay-capable command. With no Idempotency-Key in the context it is exactly
// withRLS (internal callers, tests and keyless clients are unchanged). With one it claims the key first, runs fn, and
// records finish()'s status and result before the commit.
func (s *PgStore) withRLSResult(ctx context.Context, tenantID string, fn func(pgx.Tx) error, finish func() (int, any)) error {
	claim, ok := domain.IdempotencyFrom(ctx)
	if !ok {
		return s.withRLS(ctx, tenantID, fn)
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		replay, err := claimCommand(ctx, tx, tenantID, claim, s.archiveLookup)
		if err != nil {
			return err
		}
		if replay != nil {
			return replay
		}
		if err := fn(tx); err != nil {
			return err
		}
		status, result := finish()
		return completeCommand(ctx, tx, tenantID, claim, status, result)
	})
}

// createdStatus is the HTTP status a command that may find its result already there answers with.
func createdStatus(created bool) int {
	if created {
		return 201
	}
	return 200
}

// withRLSLine runs a single-line command (match, unmatch, exception, propose, confirm, reject) under the line's
// expected-version check and, when the request carries an Idempotency-Key, stores the line as the replayable result.
//
// Order inside the transaction: claim (a replay returns here, before anything else) -> row lock + expected-version
// check -> the command -> reload the line as the result snapshot. The line is read back, not assembled by the caller,
// so a replay returns exactly what the first call committed. Without a claim and without an expected version this is
// plain withRLS, so internal callers and tests are unchanged.
func (s *PgStore) withRLSLine(ctx context.Context, tenantID, statementLineID string, fn func(pgx.Tx) error) error {
	_, claimed := domain.IdempotencyFrom(ctx)
	var snap domain.StatementLine
	return s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		if _, ok := domain.ExpectedVersion(ctx); ok {
			var current int64
			err := tx.QueryRow(ctx, `SELECT version FROM statement_lines
				WHERE statement_line_id = $1 AND tenant_id = $2 FOR UPDATE`, statementLineID, tenantID).Scan(&current)
			if err == nil {
				if err := domain.CheckExpectedVersion(ctx, current); err != nil {
					return err
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if err := fn(tx); err != nil {
			return err
		}
		if !claimed {
			return nil
		}
		return scanLine(tx.QueryRow(ctx, `SELECT `+selectColumns+` FROM statement_lines
			WHERE statement_line_id = $1 AND tenant_id = $2`, statementLineID, tenantID), &snap)
	}, func() (int, any) { return 200, &snap })
}
