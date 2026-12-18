package domain

import (
	"strings"
	"testing"
	"time"
)

func tr17Population() FXSourcePopulation {
	due := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	return FXSourcePopulation{
		Inflows:  []ExpectedCashFlow{{Amount: "1000", DueDate: due, Category: "RECEIVABLE"}, {Amount: "5", DueDate: due, Category: "RECEIVABLE"}},
		Outflows: []ExpectedCashFlow{{Amount: "400", DueDate: due, Category: "PAYABLE"}},
		BankBalances: []FXBankBalanceRef{{BankAccountID: "acct-1", BalanceID: "bal-1", Amount: "250.5",
			AsOfTimestamp: time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)}},
	}
}

func TestTR17_SourcePopulationHash(t *testing.T) {
	base := tr17Population()
	h, n, err := base.Hash()
	if err != nil || !strings.HasPrefix(h, FXSourcePopulationHashVersion) || n != 4 {
		t.Fatalf("hash %q, count %d, err %v", h, n, err)
	}

	// The same items in another order, an amount written another way, and
	// a time in another zone are the same population.
	same := tr17Population()
	same.Inflows[0], same.Inflows[1] = same.Inflows[1], same.Inflows[0]
	same.BankBalances[0].Amount = "250.5000"
	same.BankBalances[0].AsOfTimestamp = same.BankBalances[0].AsOfTimestamp.In(time.FixedZone("IST", 19800))
	if h2, _, _ := same.Hash(); h2 != h {
		t.Fatal("the hash depends on order, amount rendering or time zone")
	}

	for name, change := range map[string]func(*FXSourcePopulation){
		"inflow amount":    func(p *FXSourcePopulation) { p.Inflows[0].Amount = "1000.0001" },
		"inflow due date":  func(p *FXSourcePopulation) { p.Inflows[0].DueDate = p.Inflows[0].DueDate.Add(time.Second) },
		"inflow category":  func(p *FXSourcePopulation) { p.Inflows[0].Category = "OBLIGATION" },
		"flow direction":   func(p *FXSourcePopulation) { p.Inflows, p.Outflows = p.Outflows, p.Inflows },
		"an item removed":  func(p *FXSourcePopulation) { p.Inflows = p.Inflows[:1] },
		"a duplicate item": func(p *FXSourcePopulation) { p.Inflows = append(p.Inflows, p.Inflows[1]) },
		"balance record":   func(p *FXSourcePopulation) { p.BankBalances[0].BalanceID = "bal-2" },
		"balance account":  func(p *FXSourcePopulation) { p.BankBalances[0].BankAccountID = "acct-2" },
		"balance amount":   func(p *FXSourcePopulation) { p.BankBalances[0].Amount = "250.51" },
		"balance as-of": func(p *FXSourcePopulation) {
			p.BankBalances[0].AsOfTimestamp = p.BankBalances[0].AsOfTimestamp.Add(time.Minute)
		},
		"an account missing": func(p *FXSourcePopulation) { p.MissingBankBalances = []string{"acct-9"} },
		"no bank balances":   func(p *FXSourcePopulation) { p.BankBalances = nil },
	} {
		p := tr17Population()
		change(&p)
		if h2, _, _ := p.Hash(); h2 == h {
			t.Errorf("%s: the hash did not change", name)
		}
	}

	if _, _, err := (FXSourcePopulation{Inflows: []ExpectedCashFlow{{Amount: "not-a-number"}}}).Hash(); err == nil {
		t.Error("an unreadable amount must fail the hash, not be hashed as text")
	}
	if h, n, err := (FXSourcePopulation{}).Hash(); err != nil || n != 0 || h == "" {
		t.Errorf("empty population: %q %d %v", h, n, err)
	}
}

func TestTR17_SortFXBuckets(t *testing.T) {
	b := []FXExposureBucket{
		{MaturityBucket: "365D+", Category: "PAYABLE"},
		{MaturityBucket: "0-30D", Category: "RECEIVABLE"},
		{MaturityBucket: "UNKNOWN", Category: "X"},
		{MaturityBucket: "0-30D", Category: "PAYABLE"},
		{MaturityBucket: FXBucketCurrent, Category: FXCategoryBankBalance},
		{MaturityBucket: "31-90D", Category: "OBLIGATION"},
	}
	SortFXBuckets(b)
	var got []string
	for _, x := range b {
		got = append(got, x.MaturityBucket+"/"+x.Category)
	}
	want := "CURRENT/BANK_BALANCE,0-30D/PAYABLE,0-30D/RECEIVABLE,31-90D/OBLIGATION,365D+/PAYABLE,UNKNOWN/X"
	if strings.Join(got, ",") != want {
		t.Fatalf("order %v, want %s", got, want)
	}
}
