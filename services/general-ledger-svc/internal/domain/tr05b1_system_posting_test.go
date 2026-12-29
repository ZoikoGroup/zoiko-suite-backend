package domain_test

import (
	"fmt"
	"strings"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// Tracker TR-05b1: a system-generated posting's lineage names who authorized it and what evidence it rests on.
func TestTR05b1_ValidPostingLineage(t *testing.T) {
	base := func() *domain.PostingLineage {
		return &domain.PostingLineage{
			Authorizations: []domain.LineageAuthorization{{Role: "MAKER", PrincipalID: "p-1"}},
			Evidence:       []domain.LineageEvidence{{Kind: "DEBIT_LEG", Ref: "s-1"}},
		}
	}
	many := func(n int) *domain.PostingLineage {
		l := base()
		l.Authorizations, l.Evidence = nil, nil
		for i := 0; i < n; i++ {
			l.Authorizations = append(l.Authorizations, domain.LineageAuthorization{Role: "R", PrincipalID: fmt.Sprint("p-", i)})
			l.Evidence = append(l.Evidence, domain.LineageEvidence{Kind: "K", Ref: fmt.Sprint("e-", i)})
		}
		return l
	}
	for _, c := range []struct {
		name string
		l    func() *domain.PostingLineage
		ok   bool
	}{
		{"complete", base, true},
		{"nil", func() *domain.PostingLineage { return nil }, false},
		{"sixteen of each", func() *domain.PostingLineage { return many(16) }, true},
		{"seventeen", func() *domain.PostingLineage { return many(17) }, false},
		{"seventeen pieces of evidence", func() *domain.PostingLineage {
			l := many(16)
			l.Evidence = append(l.Evidence, domain.LineageEvidence{Kind: "K", Ref: "e-16"})
			return l
		}, false},
		{"seventeen authorizations", func() *domain.PostingLineage {
			l := many(16)
			l.Authorizations = append(l.Authorizations, domain.LineageAuthorization{Role: "R", PrincipalID: "p-16"})
			return l
		}, false},
		{"no authorization", func() *domain.PostingLineage { l := base(); l.Authorizations = nil; return l }, false},
		{"no evidence", func() *domain.PostingLineage { l := base(); l.Evidence = nil; return l }, false},
		{"a 64-character role", func() *domain.PostingLineage {
			l := base()
			l.Authorizations[0].Role = "R" + strings.Repeat("A", 63)
			return l
		}, true},
		{"a 65-character role", func() *domain.PostingLineage {
			l := base()
			l.Authorizations[0].Role = "R" + strings.Repeat("A", 64)
			return l
		}, false},
		{"a role starting with a digit", func() *domain.PostingLineage { l := base(); l.Authorizations[0].Role = "1MAKER"; return l }, false},
		{"a kind with a dash", func() *domain.PostingLineage { l := base(); l.Evidence[0].Kind = "DEBIT-LEG"; return l }, false},
		{"a 255-character principal", func() *domain.PostingLineage {
			l := base()
			l.Authorizations[0].PrincipalID = strings.Repeat("p", 255)
			return l
		}, true},
		{"a 256-character principal", func() *domain.PostingLineage {
			l := base()
			l.Authorizations[0].PrincipalID = strings.Repeat("p", 256)
			return l
		}, false},
		{"an empty reference", func() *domain.PostingLineage { l := base(); l.Evidence[0].Ref = ""; return l }, false},
		{"a padded reference", func() *domain.PostingLineage { l := base(); l.Evidence[0].Ref = "s-1 "; return l }, false},
		{"one person in two roles", func() *domain.PostingLineage {
			l := base()
			l.Authorizations = append(l.Authorizations, domain.LineageAuthorization{Role: "APPROVER", PrincipalID: "p-1"})
			return l
		}, true},
		{"the same authorization twice", func() *domain.PostingLineage {
			l := base()
			l.Authorizations = append(l.Authorizations, l.Authorizations[0])
			return l
		}, false},
		{"the same evidence twice", func() *domain.PostingLineage {
			l := base()
			l.Evidence = append(l.Evidence, l.Evidence[0])
			return l
		}, false},
		{"an authorization and evidence spelled alike", func() *domain.PostingLineage {
			l := base()
			l.Authorizations[0] = domain.LineageAuthorization{Role: "X", PrincipalID: "v"}
			l.Evidence[0] = domain.LineageEvidence{Kind: "X", Ref: "v"}
			return l
		}, true},
	} {
		if got := domain.ValidPostingLineage(c.l()); got != c.ok {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}
