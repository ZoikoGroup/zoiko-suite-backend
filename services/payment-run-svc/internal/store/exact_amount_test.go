package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/payment-run-svc/internal/domain"
	"zoiko.io/payment-run-svc/internal/middleware"
)

// TestPgStore_NetAmountStoredAndReadExactly is tracker PY-07: the instruction's amount is written
// from its exact text and read back as the column's own text, so the largest NUMERIC(18,2) value,
// which has no float64, is what Banking is sent. An amount that is not exact text creates nothing.
func TestPgStore_NetAmountStoredAndReadExactly(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := NewPgStore(pool, zap.NewNop())
	req := domain.CreateRunRequest{LegalEntityID: uuid.New().String(), PayingBankAccountRef: "acct", Currency: "USD", ValueDate: time.Now(), PaymentMethod: "ACH"}

	const largest = "9999999999999999.99"
	run, ins, err := s.CreateRun(ctx, tenant, req, []domain.RunInstruction{{
		AuthorizationID: "auth-" + uuid.NewString(), AuthorizationFingerprint: "fp", PayeeRef: "a",
		NetAmount: 1e16, NetAmountText: largest, Currency: "USD", // the float64 is deliberately wrong: only the text is written
	}}, "p1")
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if ins[0].NetAmountText != largest {
		t.Fatalf("created instruction amount = %q; want %q", ins[0].NetAmountText, largest)
	}
	list, err := s.ListInstructions(ctx, run.RunID)
	if err != nil || len(list) != 1 || list[0].NetAmountText != largest {
		t.Fatalf("read back %+v, %v; want %q", list, err, largest)
	}
	found, err := s.FindInstruction(ctx, ins[0].InstructionID)
	if err != nil || found.NetAmountText != largest {
		t.Fatalf("FindInstruction %+v, %v; want %q", found, err, largest)
	}

	var before int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM payment_runs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "10.005", "0.00", "-1.00", "1e3", "10000000000000000.00"} {
		_, _, err := s.CreateRun(ctx, tenant, req, []domain.RunInstruction{{
			AuthorizationID: "auth-" + uuid.NewString(), AuthorizationFingerprint: "fp", PayeeRef: "a",
			NetAmount: 10, NetAmountText: bad, Currency: "USD",
		}}, "p1")
		if !errors.Is(err, domain.ErrAmountNotExact) {
			t.Fatalf("amount %q: want ErrAmountNotExact, got %v", bad, err)
		}
	}
	var after int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM payment_runs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("refused amounts must create nothing: runs %d -> %d", before, after)
	}
}
