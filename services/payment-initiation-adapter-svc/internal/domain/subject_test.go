package domain

import (
	"strings"
	"testing"
	"time"
)

func subjectReq() PrepareAttemptRequest {
	return PrepareAttemptRequest{
		LegalEntityID: "le-1", PayerAccountRef: "acct-1", PayeeRef: "payee-1", Amount: "1250.4000", Currency: "GBP",
		ExecutionDate: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}
}

func authorized() AuthorizedSubject {
	return AuthorizedSubject{LegalEntityID: "le-1", PayerAccountRef: "acct-1", PayeeRef: "payee-1", Amount: "1250.4", Currency: "gbp", ExecutionDate: "2026-12-31"}
}

func TestSubjectDifferences(t *testing.T) {
	if d := SubjectDifferences(subjectReq(), authorized()); len(d) != 0 {
		t.Fatalf("the exact authorized payment must pass (500 == 500.0000, gbp == GBP): %v", d)
	}
	unbound := authorized()
	unbound.LegalEntityID, unbound.ExecutionDate = "", ""
	if d := SubjectDifferences(subjectReq(), unbound); len(d) != 0 {
		t.Fatalf("an upstream that binds no entity or date must not fail on them: %v", d)
	}

	for name, c := range map[string]struct {
		req  func(*PrepareAttemptRequest)
		auth func(*AuthorizedSubject)
		want string
	}{
		"other payee":                 {func(r *PrepareAttemptRequest) { r.PayeeRef = "payee-2" }, nil, "payee"},
		"other payer":                 {func(r *PrepareAttemptRequest) { r.PayerAccountRef = "acct-2" }, nil, "payer account"},
		"one cent more":               {func(r *PrepareAttemptRequest) { r.Amount = "1250.41" }, nil, "amount 1250.41"},
		"a fraction of a cent less":   {func(r *PrepareAttemptRequest) { r.Amount = "1250.3999" }, nil, "amount"},
		"other currency":              {func(r *PrepareAttemptRequest) { r.Currency = "EUR" }, nil, "currency"},
		"other legal entity":          {func(r *PrepareAttemptRequest) { r.LegalEntityID = "le-2" }, nil, "legal entity"},
		"a day later":                 {func(r *PrepareAttemptRequest) { r.ExecutionDate = r.ExecutionDate.Add(24 * time.Hour) }, nil, "execution date"},
		"upstream sent no payee":      {nil, func(a *AuthorizedSubject) { a.PayeeRef = "" }, "payee"},
		"upstream sent no payer":      {nil, func(a *AuthorizedSubject) { a.PayerAccountRef = " " }, "payer account"},
		"upstream sent no currency":   {nil, func(a *AuthorizedSubject) { a.Currency = "" }, "currency"},
		"upstream amount not decimal": {nil, func(a *AuthorizedSubject) { a.Amount = "abc" }, "not a decimal"},
		"upstream amount zero":        {nil, func(a *AuthorizedSubject) { a.Amount = "0" }, "not positive"},
	} {
		r, a := subjectReq(), authorized()
		if c.req != nil {
			c.req(&r)
		}
		if c.auth != nil {
			c.auth(&a)
		}
		d := SubjectDifferences(r, a)
		if len(d) != 1 || !strings.Contains(d[0], c.want) {
			t.Errorf("%s: differences %v, want one mentioning %q", name, d, c.want)
		}
	}

	// Every difference is named, not just the first.
	r := subjectReq()
	r.PayeeRef, r.Amount, r.Currency = "payee-2", "1", "EUR"
	if d := SubjectDifferences(r, authorized()); len(d) != 3 {
		t.Fatalf("want three differences, got %v", d)
	}

	// The date compares as a UTC calendar day: late evening in a later offset is still that day in UTC.
	r = subjectReq()
	r.ExecutionDate = time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("UTC+3", 3*3600)) // 2026-12-31T22:00Z
	if d := SubjectDifferences(r, authorized()); len(d) != 0 {
		t.Fatalf("same UTC day must pass: %v", d)
	}
}
