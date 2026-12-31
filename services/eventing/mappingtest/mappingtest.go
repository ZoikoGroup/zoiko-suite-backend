// Package mappingtest asserts, from a producer's own source, that every legacy
// event name it can emit has a canonical ZS-EVENT-001 type. It reads the source
// rather than a hand-kept list, so an event added without a mapping fails.
package mappingtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"zoiko.io/eventing/catalogue"
	"zoiko.io/eventing/envelope"
)

// Producer describes one service's event names.
type Producer struct {
	// Root is the service directory, relative to the test.
	Root string
	// Service is the catalogued owner, for example "contract-lifecycle-svc".
	Service string
	// Prefixes are the first segments of this service's legacy names.
	Prefixes []string
	// NotEvents are literals of that shape that are not event names.
	NotEvents []string
	// Dynamic lists, for each literal ending in "." that the source completes at
	// run time (for example "x.envelope." + status), every name it can produce.
	Dynamic map[string][]string
	// Lookup is the service's mapping.
	Lookup func(legacy string) (string, bool)
}

// Literals returns every string literal of an event-name shape in the non-test Go
// source under root, with one file that holds it.
func Literals(t testing.TB, root string, prefixes []string) map[string]string {
	t.Helper()
	shape := regexp.MustCompile(`^(` + strings.Join(prefixes, "|") + `)\.([A-Za-z0-9_]+\.)*[A-Za-z0-9_]*$`)
	found := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil && shape.MatchString(v) {
					found[v] = path
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", root, err)
	}
	return found
}

// Assert fails for any emitted name without a mapping, and for any mapping whose
// type is invalid, uncatalogued or owned by another producer.
func Assert(t *testing.T, p Producer) {
	t.Helper()
	skip := map[string]bool{}
	for _, n := range p.NotEvents {
		skip[n] = true
	}
	names := map[string]string{}
	for v, file := range Literals(t, p.Root, p.Prefixes) {
		switch {
		case skip[v]:
		case strings.HasSuffix(v, "."):
			completions, ok := p.Dynamic[v]
			if !ok {
				t.Errorf("%s builds event names from %q and the test does not list what it can produce", file, v)
			}
			for _, c := range completions {
				names[c] = file
			}
		default:
			names[v] = file
		}
	}
	// A mapping entry kept in the table is checked too.
	for prefix, completions := range p.Dynamic {
		for _, c := range completions {
			if _, ok := names[c]; !ok {
				names[c] = "dynamic " + prefix
			}
		}
	}
	if len(names) == 0 {
		t.Fatalf("no event names found under %s: the scan is broken", p.Root)
	}
	checked := 0
	for legacy, file := range names {
		canonical, ok := p.Lookup(legacy)
		if !ok {
			// The mapping table's own canonical literals are not names to map.
			t.Errorf("%s: legacy event %q has no canonical type", file, legacy)
			continue
		}
		checked++
		if !envelope.ValidType(canonical) {
			t.Errorf("%s -> %s is not a valid canonical type", legacy, canonical)
		}
		entry, ok := catalogue.Lookup(canonical)
		if !ok {
			t.Errorf("%s -> %s is not in the event catalogue", legacy, canonical)
			continue
		}
		// Section 19 names its producer by domain ("Legal"), which is no service.
		if entry.Origin == "extension" && entry.ServiceName() != p.Service {
			t.Errorf("%s -> %s is catalogued to %q, not %s", legacy, canonical, entry.Producer, p.Service)
		}
	}
	t.Logf("%s: %d legacy event names mapped", p.Service, checked)
}
