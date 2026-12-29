package handler

// TR-05c1: POST /v1/banking/statements/ingest takes an optional value_date per line. One that is not a calendar date
// YYYY-MM-DD is refused with 400 before anything is stored; the store's own guard answers the same.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/authz"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// fakeIngestStore records what reaches the store; any other BNK-03/04 call panics (the embedded interface is nil).
type fakeIngestStore struct {
	store.BNK0304Store
	got []domain.IngestStatementLinesRequest
	err error
}

func (f *fakeIngestStore) IngestStatement(_ context.Context, _ string, req domain.IngestStatementLinesRequest, _, _ string) (*domain.IngestStatementResult, error) {
	f.got = append(f.got, req)
	if f.err != nil {
		return nil, f.err
	}
	return &domain.IngestStatementResult{Created: true, Lines: []domain.StatementLine{}}, nil
}

func ingestRouter(t *testing.T, f *fakeIngestStore) (chi.Router, string) {
	t.Helper()
	srv := newPolicyAuthzServer(t, map[string]bool{"maker|" + BANKING_CONNECTION_CREATE: true, "maker|" + BANKING_STATEMENT_INGEST: true})
	h := New(store.NewMemoryStore(), authz.NewClient(srv.URL), zap.NewNop())
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	RegisterRoutes(r, h)
	RegisterBNK0304Routes(r, h, f, nil)
	w := send(r, http.MethodPost, "/v1/banking/connections", "tenant-a", "maker", map[string]string{"legal_entity_id": "le-1", "bank_name": "Bank"})
	if w.Code != http.StatusCreated {
		t.Fatalf("setup connection: %d %s", w.Code, w.Body.String())
	}
	var conn struct {
		ConnectionID string `json:"connection_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &conn)
	return r, conn.ConnectionID
}

func ingestBody(conn string, valueDates ...any) map[string]any {
	lines := []map[string]any{}
	for _, v := range valueDates {
		line := map[string]any{"posted_date": "2026-11-30T09:00:00Z", "amount": "1.00", "currency": "USD", "bank_code": "CR"}
		if v != nil {
			line["value_date"] = v
		}
		lines = append(lines, line)
	}
	return map[string]any{"connection_id": conn, "content_hash": "h-1", "statement_format": "BAI2", "statement_date": "2026-11-30T00:00:00Z",
		"opening_balance": "0", "closing_balance": "1.00", "lines": lines}
}

func TestTR05c1_IngestRefusesAValueDateThatIsNotACalendarDate(t *testing.T) {
	f := &fakeIngestStore{}
	r, conn := ingestRouter(t, f)
	for _, bad := range []string{"2026-02-30", "30/11/2026", "2026-11-30T00:00:00Z", "", "1899-12-31"} {
		w := send(r, http.MethodPost, "/v1/banking/statements/ingest", "tenant-a", "maker", ingestBody(conn, "2026-11-28", bad))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "lines[1]") || !strings.Contains(w.Body.String(), "YYYY-MM-DD") {
			t.Fatalf("%q: got %d %s, want 400 naming lines[1]", bad, w.Code, w.Body.String())
		}
	}
	// Not a string at all: the body itself is malformed.
	if w := send(r, http.MethodPost, "/v1/banking/statements/ingest", "tenant-a", "maker", ingestBody(conn, 20261130)); w.Code != http.StatusBadRequest {
		t.Fatalf("numeric value_date: got %d %s", w.Code, w.Body.String())
	}
	if len(f.got) != 0 {
		t.Fatalf("a refused statement reached the store %d time(s)", len(f.got))
	}
}

func TestTR05c1_IngestPassesTheValueDatesThroughAndAMissingOneAsNone(t *testing.T) {
	f := &fakeIngestStore{}
	r, conn := ingestRouter(t, f)
	if w := send(r, http.MethodPost, "/v1/banking/statements/ingest", "tenant-a", "maker", ingestBody(conn, "2026-11-28", nil)); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if len(f.got) != 1 || len(f.got[0].Lines) != 2 {
		t.Fatalf("store saw %+v", f.got)
	}
	if l := f.got[0].Lines; l[0].ValueDate == nil || *l[0].ValueDate != "2026-11-28" || l[1].ValueDate != nil {
		t.Fatalf("value dates reached the store as %v / %v", l[0].ValueDate, l[1].ValueDate)
	}
}

func TestTR05c1_TheStoresValueDateRefusalIsA400(t *testing.T) {
	f := &fakeIngestStore{err: domain.ErrInvalidValueDate}
	r, conn := ingestRouter(t, f)
	if w := send(r, http.MethodPost, "/v1/banking/statements/ingest", "tenant-a", "maker", ingestBody(conn, "2026-11-28")); w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s, want 400", w.Code, w.Body.String())
	}
}
