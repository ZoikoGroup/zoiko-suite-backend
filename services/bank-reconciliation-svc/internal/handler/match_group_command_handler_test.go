package handler_test

// BR-03b1: the handler's part of multi-line match groups. The group commands
// verify every counterpart exactly as the single-line paths do (so they are no
// weaker route to a match), authorize the group's entity, enforce maker-checker
// and reasons, and map each refusal to its own status.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
)

type groupCalls struct {
	proposeErr  error
	decideErr   error
	proposed    [][]string
	proposedRef [][]domain.MatchGroupRef
	proposedBy  []string
	decisions   []string // "<op>|<group>|<actor>|<reason>"
}

func (s *stubStore) ProposeMatchGroup(_ context.Context, _ string, lineIDs []string, refs []domain.MatchGroupRef, by string) (*domain.MatchGroup, error) {
	s.group.proposed = append(s.group.proposed, lineIDs)
	s.group.proposedRef = append(s.group.proposedRef, refs)
	s.group.proposedBy = append(s.group.proposedBy, by)
	if s.group.proposeErr != nil {
		return nil, s.group.proposeErr
	}
	return &domain.MatchGroup{MatchGroupID: "g-new", Status: domain.MatchGroupProposed}, nil
}

func (s *stubStore) decide(op, id, actor, reason string, to domain.MatchGroupStatus) (*domain.MatchGroup, error) {
	s.group.decisions = append(s.group.decisions, op+"|"+id+"|"+actor+"|"+reason)
	if s.group.decideErr != nil {
		return nil, s.group.decideErr
	}
	return &domain.MatchGroup{MatchGroupID: id, Status: to}, nil
}

func (s *stubStore) ConfirmMatchGroup(_ context.Context, _, id, actor string) (*domain.MatchGroup, error) {
	return s.decide("confirm", id, actor, "", domain.MatchGroupConfirmed)
}

func (s *stubStore) RejectMatchGroup(_ context.Context, _, id, actor, reason string) (*domain.MatchGroup, error) {
	return s.decide("reject", id, actor, reason, domain.MatchGroupRejected)
}

func (s *stubStore) ReverseMatchGroup(_ context.Context, _, id, actor, reason string) (*domain.MatchGroup, error) {
	return s.decide("reverse", id, actor, reason, domain.MatchGroupReversed)
}

func groupLines(s *stubStore) {
	for _, id := range []string{"l1", "l2"} {
		s.lines[id] = &domain.StatementLine{StatementLineID: id, TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("500"),
			CurrencyCode: "EUR", Status: domain.StatementLineStatusUnmatched, GLCashAccountCode: cashAcct()}
	}
}

func twoJournals() *stubLedger {
	return &stubLedger{byID: map[string]stubLedgerEntry{
		"j1": {journal: journalOn("j1", "e1", exact.Must("600"))},
		"j2": {journal: journalOn("j2", "e1", exact.Must("400"))},
	}}
}

func code(t *testing.T, body string) string {
	t.Helper()
	var b struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &b)
	return b.Error
}

// Every counterpart is verified with its owner and contributes its own net
// cash movement exactly; the lines and the verified amounts reach the store.
func TestProposeMatchGroup_VerifiesEveryJournal_AndPassesExactAmounts(t *testing.T) {
	s := newStubStore()
	groupLines(s)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals())
	rec := doRequest(r, http.MethodPost, "/v1/match-groups/", domain.ProposeMatchGroupRequest{
		StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1", "j2"}}, "maker-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.group.proposed) != 1 || strings.Join(s.group.proposed[0], ",") != "l1,l2" || s.group.proposedBy[0] != "maker-1" {
		t.Fatalf("store call: %v by %v", s.group.proposed, s.group.proposedBy)
	}
	refs := s.group.proposedRef[0]
	if len(refs) != 2 || refs[0].RefID != "j1" || refs[0].Amount.String() != "600" || refs[1].Amount.String() != "400" ||
		refs[0].RefType != domain.MatchRefJournal {
		t.Fatalf("verified refs: %+v", refs)
	}
}

func TestProposeMatchGroup_RequestShape_Is400(t *testing.T) {
	many := make([]string, domain.MaxMatchGroupLines+1)
	for i := range many {
		many[i] = "l"
	}
	tooManyJ := make([]string, domain.MaxMatchJournals+1)
	for i := range tooManyJ {
		tooManyJ[i] = "j"
	}
	for name, req := range map[string]domain.ProposeMatchGroupRequest{
		"one line":          {StatementLineIDs: []string{"l1"}, JournalIDs: []string{"j1"}},
		"no lines":          {JournalIDs: []string{"j1"}},
		"no counterpart":    {StatementLineIDs: []string{"l1", "l2"}},
		"journals and txns": {StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1"}, TransactionIDs: []string{"t1"}},
		"too many lines":    {StatementLineIDs: many, JournalIDs: []string{"j1"}},
		"too many journals": {StatementLineIDs: []string{"l1", "l2"}, JournalIDs: tooManyJ},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			groupLines(s)
			rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/", req, "maker-1")
			if rec.Code != http.StatusBadRequest || len(s.group.proposed) != 0 {
				t.Fatalf("got %d, store calls %d: %s", rec.Code, len(s.group.proposed), rec.Body.String())
			}
		})
	}
}

// A counterpart that fails verification stops the proposal before the store.
func TestProposeMatchGroup_VerificationFailuresFailClosed(t *testing.T) {
	notFinalized := journalOn("j1", "e1", exact.Must("600"))
	notFinalized.Status = "DRAFT"
	otherEntity := journalOn("j1", "e1", exact.Must("600"))
	otherEntity.LegalEntityID = "e2"
	cases := map[string]struct {
		led      *stubLedger
		noCash   bool
		wantCode int
		wantErr  string
	}{
		"unknown journal": {&stubLedger{byID: map[string]stubLedgerEntry{}}, false, http.StatusBadRequest, "ledger_verification_failed"},
		"not finalized":   {&stubLedger{byID: map[string]stubLedgerEntry{"j1": {journal: notFinalized}, "j2": {journal: journalOn("j2", "e1", exact.Must("400"))}}}, false, http.StatusBadRequest, "ledger_verification_failed"},
		"other entity":    {&stubLedger{byID: map[string]stubLedgerEntry{"j1": {journal: otherEntity}, "j2": {journal: journalOn("j2", "e1", exact.Must("400"))}}}, false, http.StatusBadRequest, "ledger_verification_failed"},
		"ledger down":     {&stubLedger{byID: map[string]stubLedgerEntry{"j1": {err: context.DeadlineExceeded}}}, false, http.StatusServiceUnavailable, "ledger_service_unavailable"},
		"no cash account": {twoJournals(), true, http.StatusUnprocessableEntity, "cash_account_unknown"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			groupLines(s)
			if c.noCash {
				s.lines["l1"].GLCashAccountCode = nil
			}
			rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, c.led), http.MethodPost, "/v1/match-groups/",
				domain.ProposeMatchGroupRequest{StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1", "j2"}}, "maker-1")
			if rec.Code != c.wantCode || code(t, rec.Body.String()) != c.wantErr || len(s.group.proposed) != 0 {
				t.Fatalf("got %d %s, store calls %d", rec.Code, rec.Body.String(), len(s.group.proposed))
			}
		})
	}
}

func TestProposeMatchGroup_UnknownLine_Is404_AndDeniedIs403(t *testing.T) {
	s := newStubStore()
	groupLines(s)
	rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/",
		domain.ProposeMatchGroupRequest{StatementLineIDs: []string{"l1", "nope"}, JournalIDs: []string{"j1"}}, "maker-1")
	if rec.Code != http.StatusNotFound || len(s.group.proposed) != 0 {
		t.Fatalf("unknown line: %d", rec.Code)
	}
	s2 := newStubStore()
	groupLines(s2)
	rec = doRequest(newRouter(s2, &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied}, twoJournals()), http.MethodPost, "/v1/match-groups/",
		domain.ProposeMatchGroupRequest{StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1", "j2"}}, "maker-1")
	if rec.Code != http.StatusForbidden || len(s2.group.proposed) != 0 {
		t.Fatalf("denied: %d", rec.Code)
	}
	if rec := doRequestAs(newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/",
		domain.ProposeMatchGroupRequest{StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1"}}, "", testTenant); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d", rec.Code)
	}
}

func TestProposeMatchGroup_StoreRefusalsHaveTheirOwnStatus(t *testing.T) {
	for err, want := range map[error][2]string{
		domain.ErrMatchGroupLinesIncompatible: {"422", "match_group_lines_incompatible"},
		domain.ErrMatchGroupTotalsDiffer:      {"422", "match_group_totals_differ"},
		domain.ErrCounterpartAlreadyMatched:   {"409", "counterpart_already_matched"},
		domain.ErrInvalidTransition:           {"422", "invalid_transition"},
		domain.ErrStatementLineNotFound:       {"404", "statement_line_not_found"},
		domain.ErrInvalidMatchGroupRequest:    {"400", "invalid_field"},
	} {
		s := newStubStore()
		groupLines(s)
		s.group.proposeErr = err
		rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/",
			domain.ProposeMatchGroupRequest{StatementLineIDs: []string{"l1", "l2"}, JournalIDs: []string{"j1", "j2"}}, "maker-1")
		if got := [2]string{http.StatusText(rec.Code), code(t, rec.Body.String())}; code(t, rec.Body.String()) != want[1] || rec.Code != atoi(want[0]) {
			t.Fatalf("%v: got %d %v, want %v", err, rec.Code, got, want)
		}
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

func proposedGroup(status domain.MatchGroupStatus) *domain.MatchGroup {
	return &domain.MatchGroup{MatchGroupID: "g-1", LegalEntityID: "e1", Status: status, ProposedByPrincipalID: "maker-1",
		BankItems: []domain.MatchGroupBankItem{{StatementLineID: "l1", Amount: exact.Must("500")}, {StatementLineID: "l2", Amount: exact.Must("500")}},
		BookItems: []domain.MatchGroupBookItem{
			{RefType: domain.MatchRefJournal, RefID: "j1", Amount: exact.Must("600"), Active: true},
			{RefType: domain.MatchRefJournal, RefID: "j2", Amount: exact.Must("400"), Active: true}}}
}

// Confirm re-verifies every counterpart against its owner, with the amounts
// the group recorded: "it was once true" is not enough.
func TestConfirmMatchGroup_ReverifiesAndDecides(t *testing.T) {
	s := newStubStore()
	groupLines(s)
	s.matchGroup = proposedGroup(domain.MatchGroupProposed)
	rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusOK || len(s.group.decisions) != 1 || s.group.decisions[0] != "confirm|g-1|checker-1|" {
		t.Fatalf("got %d %s; decisions %v", rec.Code, rec.Body.String(), s.group.decisions)
	}

	// A journal whose net movement changed since the proposal.
	s2 := newStubStore()
	groupLines(s2)
	s2.matchGroup = proposedGroup(domain.MatchGroupProposed)
	changed := &stubLedger{byID: map[string]stubLedgerEntry{
		"j1": {journal: journalOn("j1", "e1", exact.Must("600.01"))},
		"j2": {journal: journalOn("j2", "e1", exact.Must("400"))}}}
	rec = doRequest(newRouter(s2, &stubPublisher{}, &stubAuthZ{}, changed), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusBadRequest || code(t, rec.Body.String()) != "ledger_verification_failed" || len(s2.group.decisions) != 0 {
		t.Fatalf("changed journal: %d %s", rec.Code, rec.Body.String())
	}

	// Ledger down: fails closed, nothing decided.
	s3 := newStubStore()
	groupLines(s3)
	s3.matchGroup = proposedGroup(domain.MatchGroupProposed)
	down := &stubLedger{byID: map[string]stubLedgerEntry{"j1": {err: context.DeadlineExceeded}}}
	rec = doRequest(newRouter(s3, &stubPublisher{}, &stubAuthZ{}, down), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusServiceUnavailable || len(s3.group.decisions) != 0 {
		t.Fatalf("ledger down: %d", rec.Code)
	}
}

func TestConfirmMatchGroup_Refusals(t *testing.T) {
	for name, c := range map[string]struct {
		group *domain.MatchGroup
		err   error
		want  int
		code  string
		by    string
	}{
		"self-confirmation":  {proposedGroup(domain.MatchGroupProposed), domain.ErrMatchSelfConfirmation, 403, "self_confirmation_forbidden", "maker-1"},
		"inconsistent lines": {proposedGroup(domain.MatchGroupProposed), domain.ErrMatchGroupMissing, 409, "match_state_inconsistent", "checker-1"},
		"already confirmed":  {proposedGroup(domain.MatchGroupConfirmed), domain.ErrInvalidTransition, 422, "invalid_transition", "checker-1"},
		"unknown group":      {nil, nil, 404, "match_group_not_found", "checker-1"},
		"stale proposal":     {proposedGroup(domain.MatchGroupProposed), domain.ErrStaleProposal, 409, "stale_proposal", "checker-1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			groupLines(s)
			s.matchGroup = c.group
			s.group.decideErr = c.err
			led := twoJournals()
			rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, led), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, c.by)
			if rec.Code != c.want || code(t, rec.Body.String()) != c.code {
				t.Fatalf("got %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	// Denied: the group's entity is checked.
	s := newStubStore()
	s.matchGroup = proposedGroup(domain.MatchGroupProposed)
	rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied}, twoJournals()), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusForbidden || len(s.group.decisions) != 0 {
		t.Fatalf("denied: %d", rec.Code)
	}
}

// A confirmed group is not re-verified on a repeat confirm (the store refuses
// it as a bad transition) so a ledger outage doesn't mask the real answer.
func TestConfirmMatchGroup_NotProposed_DoesNotAskTheLedger(t *testing.T) {
	s := newStubStore()
	groupLines(s)
	s.matchGroup = proposedGroup(domain.MatchGroupConfirmed)
	s.group.decideErr = domain.ErrInvalidTransition
	down := &stubLedger{err: ledger.ErrJournalNotFound}
	rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, down), http.MethodPost, "/v1/match-groups/g-1/confirm", nil, "checker-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRejectAndReverseMatchGroup_NeedAReason(t *testing.T) {
	for _, op := range []string{"reject", "reverse"} {
		t.Run(op, func(t *testing.T) {
			path := "/v1/match-groups/g-1/" + op
			s := newStubStore()
			s.matchGroup = proposedGroup(domain.MatchGroupProposed)
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals())
			for name, body := range map[string]any{"missing": domain.MatchGroupDecisionRequest{}, "blank": domain.MatchGroupDecisionRequest{Reason: "   "},
				"too long": domain.MatchGroupDecisionRequest{Reason: strings.Repeat("x", 501)}} {
				if rec := doRequest(r, http.MethodPost, path, body, "checker-1"); rec.Code != http.StatusBadRequest {
					t.Fatalf("%s: got %d", name, rec.Code)
				}
			}
			if len(s.group.decisions) != 0 {
				t.Fatal("no decision without a valid reason")
			}
			rec := doRequest(r, http.MethodPost, path, domain.MatchGroupDecisionRequest{Reason: "wrong deposit slip"}, "checker-1")
			if rec.Code != http.StatusOK || s.group.decisions[0] != op+"|g-1|checker-1|wrong deposit slip" {
				t.Fatalf("got %d %s; %v", rec.Code, rec.Body.String(), s.group.decisions)
			}
			if rec := doRequest(newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, path,
				domain.MatchGroupDecisionRequest{Reason: "x"}, "checker-1"); rec.Code != http.StatusNotFound {
				t.Fatalf("unknown group: %d", rec.Code)
			}
		})
	}
}

// The existing per-line confirm answers 409 use_group_endpoint for a member
// line of a multi-line group.
func TestConfirmMatch_MemberLine_PointsToTheGroupEndpoint(t *testing.T) {
	s := newStubStore()
	maker, j1 := "maker-1", "j1"
	s.lines["l1"] = &domain.StatementLine{StatementLineID: "l1", TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("600"),
		Status: domain.StatementLineStatusPendingConfirmation, GLCashAccountCode: cashAcct(),
		ProposedJournalID: &j1, ProposedByPrincipalID: &maker}
	s.transitionErr = domain.ErrMatchGroupUseGroupEndpoint
	rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}, twoJournals()), http.MethodPost, "/v1/statement-lines/l1/confirm-match", nil, "checker-1")
	if rec.Code != http.StatusConflict || code(t, rec.Body.String()) != "use_group_endpoint" {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}
