// Package ref03 is general-ledger-svc's side of the REF-03 exchange-rate contract: how each rate type the
// accounting kernel uses (standard §23.1) is found among the rate types tenant-entity-registry-svc keeps.
//
// This is FX cutover step 3b. The table is the single place the mapping is decided; the shadow comparison
// (internal/fxshadow), the rate migration (3c) and the switch to REF-03 (3d) all read it. The decision and its
// grounds are recorded in SPEC_DEVIATIONS_REF03.md.
package ref03

import "sort"

// Registry rate types (tenant-entity-registry-svc domain.FXRateType). REF-03: "spot, average, closing, tax,
// contractual or other governed type cannot be conflated."
const (
	Spot          = "SPOT"
	Average       = "AVERAGE"
	Closing       = "CLOSING"
	Tax           = "TAX"
	Contractual   = "CONTRACTUAL"
	OtherGoverned = "OTHER_GOVERNED"
)

// RegistryTypes are every rate type REF-03 accepts.
var RegistryTypes = []string{Spot, Average, Closing, Tax, Contractual, OtherGoverned}

// Equivalence says why a GL rate type is found under a registry type.
type Equivalence string

const (
	// Identity: the same rate type under the same name.
	Identity Equivalence = "identity"
	// SpotOnDate: not a separate kind of rate but the SPOT rate of one particular date (IAS 21.21: a foreign-currency
	// transaction is recorded at "the spot exchange rate ... at the date of the transaction"; a historical rate is
	// the spot rate of the original date). The date rule stays with the kernel's FX policy. Because two GL types then
	// share one registry type, a GL rate under this mapping whose value differs from REF-03's SPOT rate for the same
	// pair and date is a conflict to resolve, never something to merge.
	SpotOnDate Equivalence = "spot_on_date"
	// GovernedExtension: a governed rate type outside the standard list. GL's APPROVED_EXTENSION and REF-03's
	// OTHER_GOVERNED are the same bucket; neither names the specific extension.
	GovernedExtension Equivalence = "governed_extension"
)

// Mapping is how one GL rate type is found in REF-03.
type Mapping struct {
	GLType       string      `json:"gl_rate_type"`
	RegistryType string      `json:"registry_rate_type"`
	Equivalence  Equivalence `json:"equivalence"`
}

var mappings = map[string]Mapping{
	"SPOT":               {"SPOT", Spot, Identity},
	"CLOSING":            {"CLOSING", Closing, Identity},
	"AVERAGE":            {"AVERAGE", Average, Identity},
	"CONTRACTUAL":        {"CONTRACTUAL", Contractual, Identity},
	"TRANSACTION":        {"TRANSACTION", Spot, SpotOnDate},
	"HISTORICAL":         {"HISTORICAL", Spot, SpotOnDate},
	"APPROVED_EXTENSION": {"APPROVED_EXTENSION", OtherGoverned, GovernedExtension},
}

// RateType returns how a GL rate type is found in REF-03; false for a type with no decided mapping.
func RateType(glType string) (Mapping, bool) {
	m, ok := mappings[glType]
	return m, ok
}

// Mappings lists every decided mapping, ordered by GL type.
func Mappings() []Mapping {
	out := make([]Mapping, 0, len(mappings))
	for _, m := range mappings {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GLType < out[j].GLType })
	return out
}

// Sharing lists, for each registry type more than one GL type maps to, those GL types. Rates under these types can
// collide (e.g. a GL TRANSACTION and a GL SPOT rate for the same pair and day); the migration must refuse a
// collision whose values differ.
func Sharing() map[string][]string {
	by := map[string][]string{}
	for _, m := range Mappings() {
		by[m.RegistryType] = append(by[m.RegistryType], m.GLType)
	}
	for k, v := range by {
		if len(v) < 2 {
			delete(by, k)
		}
	}
	return by
}
