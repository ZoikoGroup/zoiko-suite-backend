package ref03_test

import (
	"reflect"
	"testing"

	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/ref03"
)

// A rate type added to the kernel must get a decided REF-03 mapping in the same change.
func TestEveryKernelRateTypeIsMapped(t *testing.T) {
	for _, gl := range kernel.RateTypes {
		if _, ok := ref03.RateType(gl); !ok {
			t.Errorf("kernel rate type %s has no REF-03 mapping: decide it in internal/ref03 and SPEC_DEVIATIONS_REF03.md", gl)
		}
	}
	if len(ref03.Mappings()) != len(kernel.RateTypes) {
		t.Errorf("mappings %d vs kernel rate types %d: a mapping for a type the kernel does not have", len(ref03.Mappings()), len(kernel.RateTypes))
	}
}

func TestMappingsTargetRealRegistryTypes(t *testing.T) {
	valid := map[string]bool{}
	for _, r := range ref03.RegistryTypes {
		valid[r] = true
	}
	for _, m := range ref03.Mappings() {
		if !valid[m.RegistryType] {
			t.Errorf("%s maps to %q, which REF-03 does not have", m.GLType, m.RegistryType)
		}
		if m.Equivalence == ref03.Identity && m.GLType != m.RegistryType {
			t.Errorf("%s is called identity but maps to %s", m.GLType, m.RegistryType)
		}
	}
}

// The decided table, pinned: changing it is an accounting decision, not a refactor.
func TestDecidedMappings(t *testing.T) {
	want := map[string][2]string{
		"SPOT": {"SPOT", "identity"}, "CLOSING": {"CLOSING", "identity"}, "AVERAGE": {"AVERAGE", "identity"},
		"CONTRACTUAL": {"CONTRACTUAL", "identity"}, "TRANSACTION": {"SPOT", "spot_on_date"},
		"HISTORICAL": {"SPOT", "spot_on_date"}, "APPROVED_EXTENSION": {"OTHER_GOVERNED", "governed_extension"},
	}
	for gl, w := range want {
		m, _ := ref03.RateType(gl)
		if m.RegistryType != w[0] || string(m.Equivalence) != w[1] {
			t.Errorf("%s -> %s (%s), decided %s (%s)", gl, m.RegistryType, m.Equivalence, w[0], w[1])
		}
	}
	// Only SPOT is shared, and only by the spot-on-date types and SPOT itself.
	if got := ref03.Sharing(); !reflect.DeepEqual(got, map[string][]string{"SPOT": {"HISTORICAL", "SPOT", "TRANSACTION"}}) {
		t.Errorf("sharing %v", got)
	}
	// REF-03's TAX has no GL type: GL never converts at a tax rate.
	for _, m := range ref03.Mappings() {
		if m.RegistryType == ref03.Tax {
			t.Errorf("%s maps to TAX", m.GLType)
		}
	}
}
