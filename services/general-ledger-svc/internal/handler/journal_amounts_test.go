package handler_test

// ZS-DATA-001 D06: journal amounts are exact decimals. A JSON number is never passed through float64, an amount the
// ledger cannot hold exactly is refused rather than rounded by Postgres, and the wire format stays a JSON number.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// rawJournal is validCreateReq with the two line amounts given as raw JSON, exactly as a client sends them.
func rawJournal(t *testing.T, debit, credit string) map[string]any {
	t.Helper()
	b, _ := json.Marshal(validCreateReq())
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	lines := m["lines"].([]any)
	lines[0].(map[string]any)["debit_amount"] = json.RawMessage(debit)
	lines[1].(map[string]any)["credit_amount"] = json.RawMessage(credit)
	return m
}

func TestCreateJournal_AmountsAreExact(t *testing.T) {
	for name, c := range map[string]struct{ debit, credit, want string }{
		"numbers":                       {`100.30`, `100.3`, "100.3"},
		"strings":                       {`"100.30"`, `"100.3"`, "100.3"},
		"past float64's exact integers": {`9007199254740993`, `"9007199254740993"`, "9007199254740993"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			rec := doRequest(r, http.MethodPost, "/v1/journals/", rawJournal(t, c.debit, c.credit), "principal-1")
			if rec.Code != http.StatusCreated {
				t.Fatalf("got %d %s", rec.Code, rec.Body.String())
			}
			for _, ls := range s.lines {
				if ls[0].DebitAmount != domain.MustAmount(c.want) || ls[1].CreditAmount != domain.MustAmount(c.want) {
					t.Fatalf("stored %q/%q, want %s exactly", ls[0].DebitAmount, ls[1].CreditAmount, c.want)
				}
			}
			if !strings.Contains(rec.Body.String(), `"debit_amount":`+c.want) {
				t.Errorf("the response must carry the amount as a JSON number: %s", rec.Body.String())
			}
		})
	}
}

// journal_lines holds 2 decimals: a third would be rounded silently by Postgres, so it is refused here.
func TestCreateJournal_AmountBeyondLedgerPrecisionRefused(t *testing.T) {
	for _, bad := range [][2]string{{`100.005`, `100.005`}, {`-5`, `5`}, {`"abc"`, `1`}, {`1e400`, `1`}} {
		s := newStubStore()
		rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/journals/", rawJournal(t, bad[0], bad[1]), "principal-1")
		if rec.Code != http.StatusBadRequest || len(s.journals) != 0 {
			t.Errorf("%v: want 400 and nothing stored, got %d (%d journals)", bad, rec.Code, len(s.journals))
		}
	}
}
