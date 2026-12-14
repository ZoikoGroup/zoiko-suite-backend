package domain

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tolerance values below are test inputs, not a recommended policy (owner decision D03).

func offByOneCent(exp []PostingLine) []PostingLine {
	changed := append([]PostingLine(nil), exp...)
	for i := range changed {
		if changed[i].MappingKey == KeyGrossExpense {
			changed[i].Debit = "3100.4900" // expected 3100.5000
		}
	}
	return changed
}

func TestReconToleranceDefaultsToExact(t *testing.T) {
	exp := lines()
	a := ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)})
	assert.False(t, a.Matched)
	assert.Equal(t, "0.0000", a.Tolerance)
	// An unset, zero or negative tolerance leaves the comparison exact.
	assert.False(t, ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)}, ReconTolerance(nil)).Matched)
	assert.False(t, ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)}, ReconTolerance(rat("0"))).Matched)
	assert.False(t, ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)}, ReconTolerance(rat("-1"))).Matched)
}

func TestReconToleranceMatchesButNeverHidesTheDifference(t *testing.T) {
	exp := lines()
	a := ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)}, ReconTolerance(rat("0.01")))
	assert.True(t, a.Matched, "a difference equal to the tolerance is within it")
	assert.Empty(t, a.Exceptions)
	assert.Equal(t, "0.0100", a.Tolerance)
	var within []AssertionLine
	for _, l := range a.Lines {
		if l.WithinTolerance {
			within = append(within, l)
		}
	}
	require.Len(t, within, 1)
	assert.True(t, within[0].Matches)
	assert.Equal(t, "-0.0100", within[0].Difference)
	assert.Equal(t, "3100.5000", within[0].Expected)
	assert.Equal(t, "3100.4900", within[0].Actual)
}

func TestReconToleranceDoesNotExcuseALargerDifference(t *testing.T) {
	exp := lines()
	a := ReconcileResultToGL(exp, &AccountingBridge{Lines: offByOneCent(exp)}, ReconTolerance(rat("0.0099")))
	assert.False(t, a.Matched)
	require.Len(t, a.Exceptions, 1)
	assert.Equal(t, SeverityBlocking, a.Exceptions[0].Severity)
}

func TestReconToleranceAppliesToNetPay(t *testing.T) {
	net := map[string]*big.Rat{"w1": rat("100.00")}
	ins := []InstructionFact{{InstructionID: "i1", Type: PayTypeNetPay, WorkerID: wid("w1"), Amount: "99.9900", State: PayHandedOff}}
	assert.False(t, ReconcileNetPay(net, ins).Matched)
	assert.True(t, ReconcileNetPay(net, ins, ReconTolerance(rat("0.01"))).Matched)
}

func TestParseReconTolerance(t *testing.T) {
	r, err := ParseReconTolerance("")
	require.NoError(t, err)
	assert.Equal(t, 0, r.Sign())
	r, err = ParseReconTolerance(" 0.05 ")
	require.NoError(t, err)
	assert.Equal(t, "0.0500", FormatDecimal(r))
	for _, bad := range []string{"-0.01", "abc", "1.23456"} {
		_, err := ParseReconTolerance(bad)
		assert.Error(t, err, bad)
	}
}
