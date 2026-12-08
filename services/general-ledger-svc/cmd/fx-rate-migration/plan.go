package main

import (
	"math/big"
	"sort"
	"time"

	"zoiko.io/general-ledger-svc/internal/ref03"
)

// glRate is one row of GET /v1/fx-rates (kernel.FXRate as JSON).
type glRate struct {
	ID           string    `json:"fx_rate_id"`
	Base         string    `json:"base_currency"`
	Quote        string    `json:"quote_currency"`
	Rate         string    `json:"rate"`
	RateType     string    `json:"rate_type"`
	EffectiveAt  time.Time `json:"effective_at"`
	RateDate     string    `json:"rate_date"`
	Source       string    `json:"source"`
	SourceRateID string    `json:"source_rate_id"`
	IngestedAt   time.Time `json:"ingested_at"`
	Override     bool      `json:"override"`
}

// Finding kinds. Every rate the tool does not migrate is reported with one of these; nothing is dropped silently.
const (
	FindGLSuperseded     = "gl_superseded_version" // info: an earlier row GL no longer resolves to; only the effective row is migrated
	FindGLOverride       = "gl_override_excluded"  // a hand-keyed GL override rate: REF-03 needs it re-ingested as a MANUAL_EXCEPTION with evidence
	FindUnmappedType     = "gl_rate_type_unmapped" // no decided REF-03 mapping (internal/ref03); never happens for kernel types
	FindGLTypeConflict   = "conflict_gl_types"     // two GL types share one REF-03 type and date with different values (3b collision rule)
	FindUnmappedSource   = "gl_source_unmapped"    // the GL source has no declared REF-03 source class (--source)
	FindBadRate          = "gl_rate_unparseable"   // a stored GL rate that is not a positive decimal
	FindAlreadyPresent   = "already_present"       // REF-03 already has the same value in a live set
	FindRegistryConflict = "conflict_registry"     // REF-03 already has a different value
	FindRegistryError    = "registry_error"        // REF-03 could not be asked; nothing is written in that case
	FindFlagged          = "registry_flagged"      // REF-03 flagged the ingested rate (manual or outlier): left for an approver with a reason
	FindLiveSetUnknown   = "live_set_unknown"      // a live set exists for that type and date but holds none of these pairs
	FindIngested         = "ingested"
	FindApproved         = "approved"
)

// Finding is one line of the report.
type Finding struct {
	Kind         string   `json:"kind"`
	Base         string   `json:"base_currency,omitempty"`
	Quote        string   `json:"quote_currency,omitempty"`
	RegistryType string   `json:"registry_rate_type,omitempty"`
	MarketDate   string   `json:"market_date,omitempty"`
	Rate         string   `json:"rate,omitempty"`
	GLRateIDs    []string `json:"gl_rate_ids,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

// candidate is one REF-03 observation the plan would create: one pair, registry type and market date.
type candidate struct {
	Base, Quote, RegType, Date string
	Value                      *big.Rat
	Rate                       string // as stored in GL, of the row chosen as the observation's provenance
	Chosen                     glRate // the row recorded as provenance (payload_ref, observed_at, provider id)
	Contributing               []glRate
}

func (c candidate) key() string { return c.Base + "/" + c.Quote + "/" + c.RegType + "/" + c.Date }

func (c candidate) finding(kind, detail string) Finding {
	ids := make([]string, 0, len(c.Contributing))
	for _, r := range c.Contributing {
		ids = append(ids, r.ID)
	}
	return Finding{Kind: kind, Base: c.Base, Quote: c.Quote, RegistryType: c.RegType, MarketDate: c.Date, Rate: c.Rate, GLRateIDs: ids, Detail: detail}
}

// plan turns GL's stored rates into REF-03 candidates. sourceClass maps a GL source to its REF-03 source class.
//
//  1. Per pair, GL type and rate date only the row GL resolves to is kept: the latest effective_at, then the latest
//     ingested_at (kernel BestRate). Earlier rows are reported, not migrated.
//  2. A hand-keyed override is not migrated (REF-03 wants a manual exceptional rate re-ingested with its evidence).
//  3. The GL type is mapped through internal/ref03 (step 3b).
//  4. Rates landing on the same pair, REF-03 type and date must have the same value; otherwise the whole key is a
//     conflict and none of them is migrated (the 3b collision rule).
//  5. The provenance row is the one whose GL type IS the REF-03 type when there is one (e.g. GL SPOT for SPOT).
func plan(rows []glRate, sourceClass map[string]string) ([]candidate, []Finding) {
	var findings []Finding

	type glKey struct{ base, quote, typ, date string }
	effective := map[glKey]glRate{}
	for _, r := range rows {
		k := glKey{r.Base, r.Quote, r.RateType, r.RateDate}
		cur, ok := effective[k]
		if !ok {
			effective[k] = r
			continue
		}
		newer := r.EffectiveAt.After(cur.EffectiveAt) || (r.EffectiveAt.Equal(cur.EffectiveAt) && r.IngestedAt.After(cur.IngestedAt))
		older := cur
		if newer {
			effective[k], older = r, cur
		} else {
			older = r
		}
		findings = append(findings, Finding{Kind: FindGLSuperseded, Base: older.Base, Quote: older.Quote, MarketDate: older.RateDate,
			Rate: older.Rate, GLRateIDs: []string{older.ID}, Detail: "GL rate type " + older.RateType + "; a later row for the same date is the one GL resolves to"})
	}

	groups := map[string]*candidate{}
	for _, r := range effective {
		if r.Override {
			findings = append(findings, Finding{Kind: FindGLOverride, Base: r.Base, Quote: r.Quote, MarketDate: r.RateDate, Rate: r.Rate,
				GLRateIDs: []string{r.ID}, Detail: "GL rate type " + r.RateType + ": re-ingest it in REF-03 under a MANUAL_EXCEPTION source with its reason and evidence"})
			continue
		}
		m, ok := ref03.RateType(r.RateType)
		if !ok {
			findings = append(findings, Finding{Kind: FindUnmappedType, Base: r.Base, Quote: r.Quote, MarketDate: r.RateDate, Rate: r.Rate,
				GLRateIDs: []string{r.ID}, Detail: "GL rate type " + r.RateType})
			continue
		}
		v, ok := new(big.Rat).SetString(r.Rate)
		if !ok || v.Sign() <= 0 {
			findings = append(findings, Finding{Kind: FindBadRate, Base: r.Base, Quote: r.Quote, MarketDate: r.RateDate, Rate: r.Rate, GLRateIDs: []string{r.ID}})
			continue
		}
		k := r.Base + "/" + r.Quote + "/" + m.RegistryType + "/" + r.RateDate
		g := groups[k]
		if g == nil {
			g = &candidate{Base: r.Base, Quote: r.Quote, RegType: m.RegistryType, Date: r.RateDate}
			groups[k] = g
		}
		g.Contributing = append(g.Contributing, r)
	}

	var out []candidate
	for _, g := range groups {
		sort.Slice(g.Contributing, func(i, j int) bool { return g.Contributing[i].RateType < g.Contributing[j].RateType })
		var conflict bool
		for _, r := range g.Contributing {
			v, _ := new(big.Rat).SetString(r.Rate)
			if g.Value == nil {
				g.Value = v
			} else if g.Value.Cmp(v) != 0 {
				conflict = true
			}
		}
		if conflict {
			detail := "GL holds different values for one REF-03 rate:"
			for _, r := range g.Contributing {
				detail += " " + r.RateType + "=" + r.Rate
			}
			findings = append(findings, g.finding(FindGLTypeConflict, detail+". Decide which is the "+g.RegType+" rate; the other is CONTRACTUAL or OTHER_GOVERNED by an approved decision."))
			continue
		}
		g.Chosen = g.Contributing[0]
		for _, r := range g.Contributing {
			if r.RateType == g.RegType {
				g.Chosen = r
			}
		}
		g.Rate = g.Chosen.Rate
		if _, ok := sourceClass[g.Chosen.Source]; !ok {
			findings = append(findings, g.finding(FindUnmappedSource, "GL source "+quoteOr(g.Chosen.Source)+" has no declared REF-03 source class (--source NAME=CLASS)"))
			continue
		}
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	sortFindings(findings)
	return out, findings
}

func quoteOr(s string) string {
	if s == "" {
		return `""`
	}
	return `"` + s + `"`
}

func sortFindings(f []Finding) {
	sort.SliceStable(f, func(i, j int) bool {
		a, b := f[i], f[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		ka := a.Base + a.Quote + a.RegistryType + a.MarketDate
		kb := b.Base + b.Quote + b.RegistryType + b.MarketDate
		if ka != kb {
			return ka < kb
		}
		return len(a.GLRateIDs) > 0 && len(b.GLRateIDs) > 0 && a.GLRateIDs[0] < b.GLRateIDs[0]
	})
}
