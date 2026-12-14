// Command fx-rate-migration is FX cutover step 3c: it copies general-ledger-svc's own exchange rates into REF-03
// (tenant-entity-registry-svc), so that GL can later read REF-03 instead (step 3d). See SPEC_DEVIATIONS_REF03.md.
//
// It talks to both services only over their HTTP APIs, is a dry run unless --apply, and never forces: every rate it
// does not migrate is reported with the reason. Re-running after a full success writes nothing.
//
// What it migrates, per tenant: for each pair, GL rate type and rate date, the row GL resolves to (latest
// effective_at); mapped to its REF-03 rate type through internal/ref03 (step 3b); ingested by the maker as an
// observation of a REF-03 source with the GL source's name; and approved into the live rate set of its type and date
// by a different principal, the checker (REF-03: the rate operator does not approve).
//
// What it refuses, and reports instead:
//   - conflict_gl_types: two GL types that share one REF-03 type and date (SPOT, TRANSACTION, HISTORICAL) with
//     different values. Which one is the spot rate is an accounting decision.
//   - conflict_registry: REF-03 already holds a different value.
//   - gl_override_excluded: a hand-keyed GL override; REF-03 needs it re-ingested as a manual exception with evidence.
//   - gl_source_unmapped: a GL source with no declared REF-03 source class (--source NAME=CLASS).
//   - registry_flagged: REF-03 flagged the rate as manual or an outlier; an approver adds it with a reason.
//
// Usage:
//
//	go run ./cmd/fx-rate-migration --tenant <uuid> --entity <uuid> --maker <uuid> --checker <other-uuid> \
//	    --source ECB=CENTRAL_BANK --source BANK=PROVIDER --from 2020-01-01 [--to 2026-12-31] \
//	    [--gl-url http://localhost:8098] [--registry-url http://localhost:8081] [--set-name DEFAULT] \
//	    [--apply --evidence-ref CHG-1234] [--supersede SPOT:2026-09-15=<set-id>] [--report report.json] [--strict]
//
// The maker needs GL_FX_RATE_READ in GL and FX_SOURCE_MANAGE + FX_OBSERVATION_INGEST in REF-03; the checker needs
// FX_RATE_SET_APPROVE. Exit status: 0 done, 1 error, 2 --strict and something was left unmigrated.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

var sourceClasses = map[string]bool{"PROVIDER": true, "CENTRAL_BANK": true, "INTERNAL_TREASURY": true, "MANUAL_EXCEPTION": true}

// unmigrated are the finding kinds that leave a GL rate without a REF-03 counterpart.
var unmigrated = []string{FindGLOverride, FindUnmappedType, FindGLTypeConflict, FindUnmappedSource, FindBadRate,
	FindRegistryConflict, FindRegistryError, FindFlagged, FindLiveSetUnknown}

func parseDay(s string) (time.Time, error) {
	for _, l := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a date (YYYY-MM-DD) or RFC 3339 time", s)
}

func configure(args []string, now time.Time) (config, string, string, bool, error) {
	fs := flag.NewFlagSet("fx-rate-migration", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "tenant id (required)")
	entity := fs.String("entity", "", "legal entity id the calls are scoped to (required)")
	maker := fs.String("maker", "", "principal that reads GL and ingests into REF-03 (required)")
	checker := fs.String("checker", "", "different principal that approves the rate sets (required with --apply)")
	glURL := fs.String("gl-url", "http://localhost:8098", "general-ledger-svc base URL")
	regURL := fs.String("registry-url", "http://localhost:8081", "tenant-entity-registry-svc base URL")
	setName := fs.String("set-name", "DEFAULT", "REF-03 rate-set name (GL reads DEFAULT)")
	from := fs.String("from", "", "earliest effective_at to migrate (required)")
	to := fs.String("to", "", "latest effective_at to migrate (default: now)")
	apply := fs.Bool("apply", false, "write to REF-03; without it the run only reads and reports")
	evidence := fs.String("evidence-ref", "", "change/approval reference recorded on each approved set (required with --apply)")
	reportPath := fs.String("report", "", "write the JSON report here as well")
	strict := fs.Bool("strict", false, "exit 2 if any GL rate was left unmigrated")
	var sources, supersede multiFlag
	fs.Var(&sources, "source", "GL source = REF-03 source class (PROVIDER, CENTRAL_BANK, INTERNAL_TREASURY, MANUAL_EXCEPTION); repeatable")
	fs.Var(&supersede, "supersede", "TYPE:DATE=SET_ID of a live REF-03 set to supersede when the tool cannot find it; repeatable")
	if err := fs.Parse(args); err != nil {
		return config{}, "", "", false, err
	}
	var problems []string
	for name, v := range map[string]string{"--tenant": *tenant, "--entity": *entity, "--maker": *maker} {
		if strings.TrimSpace(v) == "" {
			problems = append(problems, name+" is required")
		}
	}
	cfg := config{glURL: strings.TrimRight(*glURL, "/"), registryURL: strings.TrimRight(*regURL, "/"), setName: *setName,
		maker: actor{*maker, *entity}, checker: actor{*checker, *entity}, sourceClass: map[string]string{},
		supersede: map[string]string{}, evidenceRef: strings.TrimSpace(*evidence), apply: *apply}
	if *apply {
		if strings.TrimSpace(*checker) == "" {
			problems = append(problems, "--checker is required with --apply")
		} else if *checker == *maker {
			problems = append(problems, "--checker must be a different principal from --maker (REF-03: the rate operator does not approve)")
		}
		if cfg.evidenceRef == "" {
			problems = append(problems, "--evidence-ref is required with --apply")
		}
	}
	for _, s := range sources {
		name, class, ok := strings.Cut(s, "=")
		class = strings.ToUpper(strings.TrimSpace(class))
		if !ok || strings.TrimSpace(name) == "" || !sourceClasses[class] {
			problems = append(problems, fmt.Sprintf("--source %q: want NAME=CLASS, CLASS one of PROVIDER, CENTRAL_BANK, INTERNAL_TREASURY, MANUAL_EXCEPTION", s))
			continue
		}
		cfg.sourceClass[name] = class
	}
	for _, s := range supersede {
		k, id, ok := strings.Cut(s, "=")
		if _, err := uuid.Parse(id); !ok || err != nil || !strings.Contains(k, ":") {
			problems = append(problems, fmt.Sprintf("--supersede %q: want TYPE:DATE=SET_ID", s))
			continue
		}
		cfg.supersede[k] = id
	}
	var err error
	if *from == "" {
		problems = append(problems, "--from is required")
	} else if cfg.from, err = parseDay(*from); err != nil {
		problems = append(problems, "--from: "+err.Error())
	}
	cfg.to = now
	if *to != "" {
		if cfg.to, err = parseDay(*to); err != nil {
			problems = append(problems, "--to: "+err.Error())
		} else if len(*to) == 10 {
			cfg.to = cfg.to.Add(24*time.Hour - time.Nanosecond) // a date bound includes that whole day
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return config{}, "", "", false, errors.New(strings.Join(problems, "\n"))
	}
	return cfg, *tenant, *reportPath, *strict, nil
}

func main() {
	os.Exit(realMain(os.Args[1:]))
}

func realMain(args []string) int {
	cfg, tenant, reportPath, strict, err := configure(args, time.Now().UTC())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	runID := "fx-rate-migration-" + uuid.NewString()
	m := &migration{c: newClient(30*time.Second, tenant, runID), cfg: cfg, now: time.Now,
		rep: report{RunID: runID, Tenant: tenant, Applied: cfg.apply, Counts: map[string]int{}}, sets: map[string]string{}}
	runErr := m.run(context.Background())

	out, _ := json.MarshalIndent(m.rep, "", "  ")
	if reportPath != "" {
		if err := os.WriteFile(reportPath, out, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "writing the report:", err)
		}
	}
	fmt.Println(string(out))
	if runErr != nil {
		fmt.Fprintln(os.Stderr, "fx-rate-migration:", runErr)
		return 1
	}
	if strict {
		for _, k := range unmigrated {
			if m.rep.Counts[k] > 0 {
				return 2
			}
		}
	}
	return 0
}
