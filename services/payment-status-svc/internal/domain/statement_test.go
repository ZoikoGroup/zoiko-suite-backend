package domain_test

import (
	"strings"
	"testing"

	"zoiko.io/payment-status-svc/internal/domain"
)

func subject() domain.AttemptSubject {
	return domain.AttemptSubject{AttemptID: "att-1", EndToEndID: "e2e-1", Amount: "1250.4000", Currency: "GBP", PayerAccountRef: "acct-1"}
}

func line() domain.StatementTransaction {
	return domain.StatementTransaction{StatementLineID: "line-1", BankAccountID: "acct-1", Amount: "-1250.4", Currency: "gbp", RawReference: "e2e-1"}
}

func TestDecideStatementMatch(t *testing.T) {
	type tc struct {
		name           string
		status         domain.ExecutionStatus
		conflict, dup  bool
		mutate         func(*domain.AttemptSubject, *domain.StatementTransaction)
		want, inReason string
	}
	none := func(*domain.AttemptSubject, *domain.StatementTransaction) {}
	cases := []tc{
		{"submitted settles", domain.StatusSubmitted, false, false, none, domain.MatchSettled, "debited"},
		{"pending unknown settles", domain.StatusPendingUnknown, false, false, none, domain.MatchSettled, ""},
		{"prepared settles", domain.StatusPrepared, false, false, none, domain.MatchSettled, ""},
		{"accepted settles", domain.StatusAccepted, false, false, none, domain.MatchSettled, ""},
		{"settled confirms", domain.StatusSettled, false, false, none, domain.MatchConfirmed, ""},
		{"rejected conflicts", domain.StatusRejected, false, false, none, domain.MatchConflict, "REJECTED"},
		{"cancelled conflicts", domain.StatusCancelled, false, false, none, domain.MatchConflict, "CANCELLED"},
		{"returned conflicts", domain.StatusReturned, false, false, none, domain.MatchConflict, "RETURNED"},
		{"open exception holds, even on a mismatch", domain.StatusSubmitted, true, true,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "-1" }, domain.MatchHeld, "open exception"},
		{"second line is a duplicate debit", domain.StatusSettled, false, true, none, domain.MatchConflict, "duplicate debit"},
		{"amount one minor unit short", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "-1250.39" }, domain.MatchConflict, "amount -1250.39"},
		{"amount beyond 2 dp differs", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "-1250.4001" }, domain.MatchConflict, "amount"},
		{"money in is not a payment", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "1250.4" }, domain.MatchConflict, "not money out"},
		{"negative zero is not money out", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "-0" }, domain.MatchConflict, "not money out"},
		{"amount not a decimal", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "abc" }, domain.MatchConflict, "not a decimal"},
		{"currency differs", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Currency = "EUR" }, domain.MatchConflict, "currency EUR"},
		{"other account", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.BankAccountID = "acct-2" }, domain.MatchConflict, "account"},
		{"legacy connection without an account", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.BankAccountID = " " }, domain.MatchConflict, "account"},
		{"mismatch on a settled payment is still a conflict", domain.StatusSettled, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) { l.Amount = "-1" }, domain.MatchConflict, "amount -1"},
		{"all differences are named", domain.StatusSubmitted, false, false,
			func(_ *domain.AttemptSubject, l *domain.StatementTransaction) {
				l.Amount, l.Currency, l.BankAccountID = "-1", "EUR", "acct-2"
			}, domain.MatchConflict, "account \"acct-2\""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, l := subject(), line()
			c.mutate(&s, &l)
			got, reason := domain.DecideStatementMatch(c.status, c.conflict, c.dup, s, l)
			if got != c.want {
				t.Fatalf("outcome = %s (%s), want %s", got, reason, c.want)
			}
			if !strings.Contains(reason, c.inReason) {
				t.Fatalf("reason %q does not mention %q", reason, c.inReason)
			}
			if c.name == "all differences are named" && strings.Count(reason, ";") != 2 {
				t.Fatalf("reason %q should list three differences", reason)
			}
		})
	}
}
