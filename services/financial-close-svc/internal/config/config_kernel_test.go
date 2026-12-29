package config

import (
	"reflect"
	"testing"
)

func TestKernelCloseFlags(t *testing.T) {
	t.Setenv("CLOSE_SIGNING_KEY", "k")
	set := func(gate, seal, require string) *Config {
		t.Setenv("KERNEL_CLOSE_GATE_MODE", gate)
		t.Setenv("KERNEL_PERIOD_SEAL_MODE", seal)
		t.Setenv("KERNEL_REQUIRED_RECONCILIATIONS", require)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// the evidence gate is off unless asked for; the seal is on unless switched off by name: it is the fence between a hard
	// close and a posting in flight
	if c := set("", "", ""); c.KernelCloseGateMode != "off" || c.KernelPeriodSealMode != "enforce" || c.KernelModeInvalid || len(c.KernelRequiredReconciliations) != 0 {
		t.Fatalf("%+v", c)
	}
	if c := set("", "off", ""); c.KernelPeriodSealMode != "off" || c.KernelModeInvalid {
		t.Fatalf("an explicit off is honoured: %+v", c)
	}
	if c := set("", "of", ""); c.KernelPeriodSealMode != "enforce" || !c.KernelModeInvalid {
		t.Fatalf("a typo enforces: %+v", c)
	}
	c := set("enforce", "ENFORCE", " ar_gl, AP_GL ,,bank_gl")
	if c.KernelCloseGateMode != "enforce" || c.KernelPeriodSealMode != "enforce" || c.KernelModeInvalid {
		t.Fatalf("%+v", c)
	}
	if !reflect.DeepEqual(c.KernelRequiredReconciliations, []string{"AR_GL", "AP_GL", "BANK_GL"}) {
		t.Fatalf("%v", c.KernelRequiredReconciliations)
	}
	// a typo does not switch a control off: it enforces, and says so
	if c = set("enfroce", "", ""); c.KernelCloseGateMode != "enforce" || !c.KernelModeInvalid {
		t.Fatalf("%+v", c)
	}
}

// REF-05 authoritative is the end state of the period cutover: a hard close there must fence in-flight postings.
func TestAuthoritativePeriodsRequireTheKernelSeal(t *testing.T) {
	t.Setenv("CLOSE_SIGNING_KEY", "k")
	t.Setenv("PERIOD_SERVICE_MIRROR", "authoritative")
	t.Setenv("KERNEL_PERIOD_SEAL_MODE", "off")
	if _, err := Load(); err == nil {
		t.Fatal("authoritative periods with the kernel seal off must refuse to start")
	}
	t.Setenv("KERNEL_PERIOD_SEAL_MODE", "")
	if c, err := Load(); err != nil || c.KernelPeriodSealMode != "enforce" || !c.PeriodAuthoritative {
		t.Fatalf("%+v %v", c, err)
	}
}
