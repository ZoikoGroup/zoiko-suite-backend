package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	"zoiko.io/intercompany-accounting-svc/internal/ledger"
)

// Tracker TR-05b1 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B19): treasury-svc's workload pairs a settled
// cross-entity transfer's journal, and only such a journal.

const pairedTransfer = "6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f"

// recordingAuthZ records each check as principal|entity|action and refuses deny (when set) with err.
type recordingAuthZ struct {
	checks []string
	deny   string
	err    error
}

func (a *recordingAuthZ) CheckAllowed(_ context.Context, principal, entity, action string) error {
	k := principal + "|" + entity + "|" + action
	a.checks = append(a.checks, k)
	if a.err != nil && (a.deny == "" || strings.HasSuffix(k, a.deny)) {
		return a.err
	}
	return nil
}

// transferJournalLedger answers with the transfer's journal as general-ledger-svc posts it for treasury.
func transferJournalLedger() *stubLedger {
	src := pairedTransfer
	l := ledgerWithSourceJournal("le-us", "USD")
	l.journal.SourceEventID, l.journal.SourceExecutionKind = &src, "EVENT"
	return l
}

func pairBody() map[string]any {
	return map[string]any{"source_legal_entity_id": "le-us", "target_legal_entity_id": "le-uk",
		"source_journal_id": "j-transfer", "amount": "5000", "currency_code": "USD"}
}

func TestTR05b1_TreasuryPairsATransfersJournalAsItself(t *testing.T) {
	s := newStubStoreReal()
	a := &recordingAuthZ{}
	r := newRouter(s, a, transferJournalLedger())
	res := asTreasuryIC(r, http.MethodPost, "/v1/intercompany/entries", pairBody())
	if res.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", res.Code, res.Body)
	}
	var e domain.IntercompanyEntry
	if err := json.Unmarshal(res.Body.Bytes(), &e); err != nil || e.CreatedByWorkload == nil || *e.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("the pair records the workload: %v %s", err, res.Body)
	}
	if len(s.createdEvents) != 1 || s.createdEvents[0].actorID != icTreasuryPrincipal {
		t.Fatalf("created by the workload principal: %+v", s.createdEvents)
	}
	want := []string{icTreasuryPrincipal + "|le-us|INTERCOMPANY_TREASURY_TRANSFER_PAIR", icTreasuryPrincipal + "|le-uk|INTERCOMPANY_TREASURY_TRANSFER_PAIR"}
	if !slices.Equal(a.checks, want) {
		t.Fatalf("both entities under the workload's own action, nothing else: %v", a.checks)
	}
	// The same pair again (an answer lost) is the same pair.
	again := asTreasuryIC(r, http.MethodPost, "/v1/intercompany/entries", pairBody())
	if again.Code != http.StatusOK || len(s.createdEvents) != 1 || !strings.Contains(again.Body.String(), e.IntercompanyEntryID) {
		t.Fatalf("replay: %d %s", again.Code, again.Body)
	}
	// A person creates a pair as before: no workload recorded, checked as INTERCOMPANY_ENTRY_CREATE on the source.
	a.checks = nil
	pb := pairBody()
	pb["source_journal_id"] = "j-person"
	pr := doReq(r, http.MethodPost, "/v1/intercompany/entries", pb, "principal-1")
	if pr.Code != http.StatusCreated || strings.Contains(pr.Body.String(), "created_by_workload") ||
		!slices.Equal(a.checks, []string{"principal-1|le-us|INTERCOMPANY_ENTRY_CREATE"}) {
		t.Fatalf("person: %d %s %v", pr.Code, pr.Body, a.checks)
	}
}

func TestTR05b1_TheWorkloadPairsOnlyATransfersJournal(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		name   string
		mutate func(*ledger.JournalDetail)
	}{
		{"a manual journal (no execution wrote it)", func(j *ledger.JournalDetail) { j.SourceExecutionKind = "" }},
		{"an approved journal's execution", func(j *ledger.JournalDetail) { j.SourceExecutionKind = "APPROVED_JOURNAL" }},
		{"no source event", func(j *ledger.JournalDetail) { j.SourceEventID = nil }},
		{"a source that is not a transfer's id", func(j *ledger.JournalDetail) { j.SourceEventID = str("ap-invoice-77") }},
		{"an upper-case id", func(j *ledger.JournalDetail) { j.SourceEventID = str(strings.ToUpper(pairedTransfer)) }},
		{"a correction", func(j *ledger.JournalDetail) { j.CorrectionOfJournalID = str("j-original") }},
		{"another entity's journal", func(j *ledger.JournalDetail) { j.LegalEntityID = "le-de" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStoreReal()
			l := transferJournalLedger()
			c.mutate(l.journal)
			res := asTreasuryIC(newRouter(s, &recordingAuthZ{}, l), http.MethodPost, "/v1/intercompany/entries", pairBody())
			if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "workload_scope") || len(s.entries) != 0 {
				t.Fatalf("expected 403 workload_scope and nothing created, got %d %s", res.Code, res.Body)
			}
		})
	}
	// No journal at all, and general-ledger-svc down.
	s := newStubStoreReal()
	if res := asTreasuryIC(newRouter(s, &recordingAuthZ{}, &stubLedger{}), http.MethodPost, "/v1/intercompany/entries", pairBody()); res.Code != http.StatusForbidden || len(s.entries) != 0 {
		t.Fatalf("missing journal: %d %s", res.Code, res.Body)
	}
	if res := asTreasuryIC(newRouter(s, &recordingAuthZ{}, &stubLedger{err: domain.ErrGLServiceUnavailable}), http.MethodPost, "/v1/intercompany/entries", pairBody()); res.Code != http.StatusServiceUnavailable || len(s.entries) != 0 {
		t.Fatalf("GL down: %d %s", res.Code, res.Body)
	}
	// A person may still pair a manual journal (the person's own controls apply, A6).
	l := transferJournalLedger()
	l.journal.SourceExecutionKind, l.journal.SourceEventID = "", nil
	if res := doReq(newRouter(s, &recordingAuthZ{}, l), http.MethodPost, "/v1/intercompany/entries", pairBody(), "principal-1"); res.Code != http.StatusCreated {
		t.Fatalf("person, manual journal: %d %s", res.Code, res.Body)
	}
}

func TestTR05b1_TheWorkloadNeedsBothEntities(t *testing.T) {
	for _, c := range []struct {
		name, deny string
		err        error
		code       int
	}{
		{"no grant on the source", "le-us|INTERCOMPANY_TREASURY_TRANSFER_PAIR", domain.ErrAuthorizationDenied, http.StatusForbidden},
		{"no grant on the target", "le-uk|INTERCOMPANY_TREASURY_TRANSFER_PAIR", domain.ErrAuthorizationDenied, http.StatusForbidden},
		{"authorization-svc down", "", errors.New("connection refused"), http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStoreReal()
			res := asTreasuryIC(newRouter(s, &recordingAuthZ{deny: c.deny, err: c.err}, transferJournalLedger()), http.MethodPost, "/v1/intercompany/entries", pairBody())
			if res.Code != c.code || len(s.entries) != 0 {
				t.Fatalf("expected %d and nothing created, got %d %s", c.code, res.Code, res.Body)
			}
		})
	}
}

// A pair already recorded for the journal is the workload's answer only when it is that transfer's pair: otherwise the
// workload could read any pair by naming its journal.
func TestTR05b1_AnotherPairForTheJournalIsAConflict(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"another target", func(b map[string]any) { b["target_legal_entity_id"] = "le-de" }},
		{"another source", func(b map[string]any) { b["source_legal_entity_id"] = "le-fr" }},
		{"another amount", func(b map[string]any) { b["amount"] = "5000.01" }},
		{"another currency", func(b map[string]any) { b["currency_code"] = "EUR" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStoreReal()
			r := newRouter(s, &recordingAuthZ{}, transferJournalLedger())
			if res := doReq(r, http.MethodPost, "/v1/intercompany/entries", pairBody(), "principal-1"); res.Code != http.StatusCreated {
				t.Fatalf("person's pair: %d %s", res.Code, res.Body)
			}
			b := pairBody()
			c.mutate(b)
			res := asTreasuryIC(r, http.MethodPost, "/v1/intercompany/entries", b)
			if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "source_journal_conflict") || len(s.entries) != 1 {
				t.Fatalf("expected 409, got %d %s", res.Code, res.Body)
			}
		})
	}
	// The same pair a person already created is the workload's answer (5000 and 5000.00 are the same amount).
	s := newStubStoreReal()
	r := newRouter(s, &recordingAuthZ{}, transferJournalLedger())
	if res := doReq(r, http.MethodPost, "/v1/intercompany/entries", pairBody(), "principal-1"); res.Code != http.StatusCreated {
		t.Fatalf("person's pair: %d", res.Code)
	}
	b := pairBody()
	b["amount"] = "5000.00"
	if res := asTreasuryIC(r, http.MethodPost, "/v1/intercompany/entries", b); res.Code != http.StatusOK || len(s.entries) != 1 {
		t.Fatalf("the person's pair for the workload: %d %s", res.Code, res.Body)
	}
}

// Tracker TR-05b2: the exact request treasury-svc's workload sends (pinned in treasury-svc's
// internal/clients/tr05b2_workload_transfer_test.go) pairs the transfer's journal.
const treasurysPairRequest = `{"amount":250.5,"currency_code":"USD","source_journal_id":"j-corr","source_legal_entity_id":"ent-a","target_legal_entity_id":"ent-b"}`

func TestTR05b2_TreasurysOwnRequestIsAccepted(t *testing.T) {
	s := newStubStoreReal()
	l := transferJournalLedger()
	l.journal.JournalID, l.journal.LegalEntityID, l.journal.CurrencyCode = "j-corr", "ent-a", "USD"
	res := asTreasuryIC(newRouter(s, &recordingAuthZ{}, l), http.MethodPost, "/v1/intercompany/entries", json.RawMessage(treasurysPairRequest))
	if res.Code != http.StatusCreated {
		t.Fatalf("treasury's request: %d %s", res.Code, res.Body)
	}
}
