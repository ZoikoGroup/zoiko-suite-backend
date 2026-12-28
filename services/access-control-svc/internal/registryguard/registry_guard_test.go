// Package registryguard holds repo-level guard tests over the authorization registry (Round-2 directive Q3/Q4).
//
// They need no database and no cross-module import: they parse the access-control migrations for the registered action
// names and role-template grants, and the Legal services' handler sources and OpenAPI files for the action names those
// services enforce. They fail when a Legal handler enforces a name the registry does not know (so no bundle can grant
// it and the route refuses everyone), when one of the 11 unverified candidate names from the notes appears as an
// identifier anywhere, when a template grants a wildcard, and when an audit permission (Q4) is granted anywhere but its
// own deny-by-default template.
//
// Limits, stated plainly: the scanner sees string-literal action names bound to identifiers containing "action" and
// literals passed straight to CheckAllowed/authorize calls, plus x-required-action in OpenAPI. A name built at runtime
// would not be seen. Migrations are parsed as text, not executed.
package registryguard

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// legalServices are the services whose handlers enforce Legal-domain actions (plus evidence-manifest-svc for Q4 and
// jurisdiction-rules-svc, which owns the rule packs Legal certifies against).
var legalServices = []string{
	"obligation-tracking-svc", "obligations-svc", "corporate-actions-svc", "contract-lifecycle-svc",
	"board-resolutions-svc", "filing-tracker-svc", "jurisdiction-rules-svc", "evidence-manifest-svc",
}

// candidateNames are the strings from the notes that are STILL not established code identifiers. The other five of the 11
// (the S1/L17 approved set below) were approved by directive ZS-LEG-DEC-055 and registered by migration 000094 (and 000095).
var candidateNames = []string{
	"SHARE_FILING_CALLBACK_RECORD", // the callback route enforces no ACL action (signature plus workload identity); nothing to split
	"LICENCE_DEADLINE_PREVIEW",     // read-only; already OBLIGATION_READ, which is separate from evaluate; nothing to split
}

// splitAliases098 are the six candidates verified as materially distinct from the broad action their route enforces today, and the four new
// proposed actions of directive ZS-LEG-DEC-083 (E3/E4/D4/D5). Migration 000098 registers them, tier is a suggestion, granted to nothing.
var splitAliases098 = map[string]string{
	"OBLIGATION_DISPUTE_DEADLINE_OVERRIDE": "CRITICAL", "OBLIGATION_DISPUTE_RECONCILE": "HIGH", "REGISTER_EVIDENCE_SUPERSEDE_APPROVE": "HIGH",
	"SHARE_FILING_REVIEW": "HIGH", "SHARE_FILING_RESOLVE": "HIGH", "LICENCE_DEADLINE_EVALUATE": "HIGH",
	"CAP_TABLE_CERTIFICATION_SUSPEND": "CRITICAL", "CAP_TABLE_CERTIFICATION_REVOKE_APPROVE": "CRITICAL",
	"OBLIGATION_DISPUTE_ESCALATE_URGENT": "CRITICAL", "OBLIGATION_DISPUTE_REMEDY_FULFIL": "CRITICAL",
}

// approvedS1Names are the five candidates approved by directive S1/L17 (split material privileges) plus the approved quarantine list read (migration 000094), plus the historical evidence list read (migration 000095). Seven in all.
var approvedS1Names = []string{
	"REGISTER_EVIDENCE_RESTRICT", "CONTRACT_JURISDICTION_CERTIFY", "CONTRACT_IMPORT",
	"CONTRACT_HISTORICAL_EVIDENCE_INTAKE", "CONTRACT_HISTORICAL_EVIDENCE_REVIEW",
	"OBLIGATION_DISPUTE_QUARANTINE_READ", // user-approved addition to migration 000094 (not one of the 11 candidates)
	"CONTRACT_HISTORICAL_EVIDENCE_READ", // migration 000095
}

// notAuthorizationActions are uppercase tokens the scanner matches that are not authorization checks.
var notAuthorizationActions = map[string]string{
	"JURISDICTION_PAYMENT_TERM_SUPERSEDE": "decision-ledger action label written by jurisdiction-rules-svc (decision_ledger.go), not passed to the authorization service",
}

var (
	rowRe      = regexp.MustCompile(`(?m)^\s*\('([A-Za-z0-9_.]+)'\s*,\s*'([A-Z]+)'`)
	tplRe      = regexp.MustCompile(`(?s)\(\s*'([A-Z0-9_]+)'\s*,\s*(\d+)\s*,\s*ARRAY\[([^\]]*)\]`)
	arrayRe    = regexp.MustCompile(`(?s)ARRAY\[([^\]]*)\]`)
	quotedRe   = regexp.MustCompile(`'([^']*)'`)
	actionName = `[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+`
	constRe    = regexp.MustCompile(`(?m)^\s*(?:const\s+|var\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:[A-Za-z.\[\]]+\s*)?=\s*"(` + actionName + `)"`)
	callRe     = regexp.MustCompile(`(?:CheckAllowed|[aA]uthorize\w*)\([^)\n]*"(` + actionName + `)"`)
	openapiRe  = regexp.MustCompile(`(?m)x-required-action:\s*(` + actionName + `)\b`)
)

func servicesDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d, "access-control-svc", "deployments", "migrations")); err != nil {
		t.Fatalf("services directory not found at %s: %v", d, err)
	}
	return d
}

type migration struct{ name, text string }

func upMigrations(t *testing.T) []migration {
	t.Helper()
	dir := filepath.Join(servicesDir(t), "access-control-svc", "deployments", "migrations")
	files, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations in %s: %v", dir, err)
	}
	sort.Strings(files)
	var out []migration
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, migration{filepath.Base(f), string(b)})
	}
	return out
}

func registered(ms []migration) map[string]string {
	reg := map[string]string{}
	for _, m := range ms {
		for _, r := range rowRe.FindAllStringSubmatch(m.text, -1) {
			if _, ok := reg[r[1]]; !ok {
				reg[r[1]] = m.name
			}
		}
	}
	return reg
}

type grant struct{ template, migration string }

// grants maps an action to every role-template version that lists it.
func grants(ms []migration) map[string][]grant {
	out := map[string][]grant{}
	for _, m := range ms {
		for _, r := range tplRe.FindAllStringSubmatch(m.text, -1) {
			if _, err := strconv.Atoi(r[2]); err != nil {
				continue
			}
			for _, q := range quotedRe.FindAllStringSubmatch(r[3], -1) {
				out[q[1]] = append(out[q[1]], grant{r[1], m.name})
			}
		}
	}
	return out
}

// enforced returns action name -> where it was found.
func enforced(t *testing.T) map[string]string {
	t.Helper()
	root := servicesDir(t)
	out := map[string]string{}
	add := func(name, where string) {
		if _, skip := notAuthorizationActions[name]; skip {
			return
		}
		if _, ok := out[name]; !ok {
			out[name] = where
		}
	}
	for _, svc := range legalServices {
		for _, sub := range []string{"handler", "authz"} {
			dir := filepath.Join(root, svc, "internal", sub)
			_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
				if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
					return nil
				}
				b, rerr := os.ReadFile(p)
				if rerr != nil {
					t.Fatal(rerr)
				}
				rel := svc + "/internal/" + sub + "/" + filepath.Base(p)
				for _, m := range constRe.FindAllStringSubmatch(string(b), -1) {
					id := strings.ToLower(m[1])
					if (strings.Contains(id, "action") && !strings.Contains(id, "actiontype") && !strings.Contains(id, "actionstatus")) || svc == "evidence-manifest-svc" {
						add(m[2], rel)
					}
				}
				for _, m := range callRe.FindAllStringSubmatch(string(b), -1) {
					add(m[1], rel)
				}
				return nil
			})
		}
		if b, err := os.ReadFile(filepath.Join(root, svc, "openapi.yaml")); err == nil {
			for _, m := range openapiRe.FindAllStringSubmatch(string(b), -1) {
				add(m[1], svc+"/openapi.yaml")
			}
		}
	}
	return out
}

func TestEveryActionEnforcedByALegalServiceIsRegistered(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	enf := enforced(t)
	if len(reg) < 1000 {
		t.Fatalf("scanner sanity: only %d registered actions parsed from migrations", len(reg))
	}
	if len(enf) < 100 {
		t.Fatalf("scanner sanity: only %d enforced actions found in the Legal services", len(enf))
	}
	for _, must := range []string{"OBLIGATION_DISPUTE_RESOLVE", "REGISTER_EVIDENCE_RECORD", "SHARE_FILING_ACKNOWLEDGE", "CONTRACT_REVIEW_DECIDE", "OBLIGATION_CLOCK_CREATE", "SAMPLE_EXECUTE"} {
		if _, ok := enf[must]; !ok {
			t.Errorf("scanner sanity: %s is enforced in code but was not found by the scanner", must)
		}
	}
	var missing []string
	for name, where := range enf {
		if _, ok := reg[name]; !ok {
			missing = append(missing, name+" (enforced at "+where+")")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("%d action(s) enforced by Legal services are not registered in access-control permission_definitions, "+
			"so no bundle can grant them and the route refuses everyone:\n  %s", len(missing), strings.Join(missing, "\n  "))
	}
}

// The 11 candidate names are proposals, not identifiers. They must not be registered, aliased, granted or enforced until
// an approved compatibility migration says otherwise; that migration must update this test in the same change.
func TestUnverifiedCandidateNamesAreNotRegisteredGrantedOrEnforced(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	gr := grants(ms)
	enf := enforced(t)
	for _, n := range candidateNames {
		if where, ok := reg[n]; ok {
			t.Errorf("%s is registered (first in %s): candidate names must not be registered as inert aliases", n, where)
		}
		if g := gr[n]; len(g) > 0 {
			t.Errorf("%s is granted by template %v", n, g)
		}
		if where, ok := enf[n]; ok {
			t.Errorf("%s is enforced at %s without being registered or verified", n, where)
		}
		for _, m := range ms {
			if strings.Contains(m.text, "'"+n+"'") {
				t.Errorf("%s appears in migration %s", n, m.name)
			}
		}
	}
}

func TestNoTemplateGrantsAWildcard(t *testing.T) {
	ms := upMigrations(t)
	for _, m := range ms {
		for _, a := range arrayRe.FindAllStringSubmatch(m.text, -1) {
			for _, q := range quotedRe.FindAllStringSubmatch(a[1], -1) {
				v := q[1]
				if strings.ContainsAny(v, "*%") || strings.HasSuffix(v, "_ALL") || strings.HasSuffix(v, ".*") || v == "ALL" {
					t.Errorf("migration %s: array holds wildcard-like grant %q", m.name, v)
				}
			}
		}
		for _, r := range rowRe.FindAllStringSubmatch(m.text, -1) {
			if strings.ContainsAny(r[1], "*%") {
				t.Errorf("migration %s registers wildcard-like action %q", m.name, r[1])
			}
		}
	}
}

// The 21 voting, binding, execution and IP policy actions of migration 000085: each is granted only by the templates that
// migration created, and no template holds both sides of a maker-checker pair.
func TestMigration000085TwentyOneActionsAreGrantedOnlyToTheirOwnTemplates(t *testing.T) {
	ms := upMigrations(t)
	var m85 *migration
	for i := range ms {
		if strings.HasPrefix(ms[i].name, "000085_") {
			m85 = &ms[i]
		}
	}
	if m85 == nil {
		t.Fatal("migration 000085 not found")
	}
	// Only the permission_definitions INSERT, not the template rows below it.
	head := m85.text[:strings.Index(m85.text, "INSERT INTO role_templates")]
	var actions []string
	for _, r := range rowRe.FindAllStringSubmatch(head, -1) {
		actions = append(actions, r[1])
	}
	if len(actions) != 21 {
		t.Fatalf("migration 000085 registers %d actions, the directive reviews 21: %v", len(actions), actions)
	}
	ownTemplates := map[string]bool{}
	for _, r := range tplRe.FindAllStringSubmatch(m85.text, -1) {
		ownTemplates[r[1]] = true
	}
	gr := grants(ms)
	for _, a := range actions {
		if len(gr[a]) == 0 {
			t.Errorf("%s is registered but no template grants it", a)
		}
		for _, g := range gr[a] {
			if !ownTemplates[g.template] {
				t.Errorf("%s is granted by template %s (migration %s), which is not one of migration 000085's own templates", a, g.template, g.migration)
			}
		}
	}
	// Maker-checker pairs: the two sides never sit in one template version.
	pairs := [][2]string{
		{"VOTING_POLICY_CREATE", "VOTING_POLICY_APPROVE"}, {"IDENTITY_BINDING_RECORD", "IDENTITY_BINDING_VERIFY"},
		{"RESOLUTION_PROXY_RECORD", "RESOLUTION_PROXY_VERIFY"}, {"RESOLUTION_EXTERNAL_ADOPTION_RECORD", "RESOLUTION_EXTERNAL_ADOPTION_VERIFY"},
		{"CONTRACT_EXECUTION_POLICY_AUTHOR", "CONTRACT_EXECUTION_POLICY_APPROVE"}, {"CONTRACT_EXECUTION_EVIDENCE_SUBMIT", "CONTRACT_EXECUTION_EVIDENCE_REVIEW"},
		{"IP_REVIEW_POLICY_AUTHOR", "IP_REVIEW_POLICY_APPROVE"},
	}
	for _, p := range pairs {
		together := map[string]bool{}
		for _, g := range gr[p[0]] {
			together[g.template] = true
		}
		for _, g := range gr[p[1]] {
			if together[g.template] {
				t.Errorf("template %s holds both %s and %s", g.template, p[0], p[1])
			}
		}
	}
}

// Q4: AUDIT_POPULATION_WRITE/READ, SAMPLE_DESIGN_WRITE/READ and SAMPLE_EXECUTE stay deny-by-default: registered, granted
// only by the three audit templates of migration 000084, never to an existing role, and execution is kept apart from design.
func TestQ4AuditPermissionsRemainDenyByDefault(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	gr := grants(ms)
	audit := []string{"AUDIT_POPULATION_WRITE", "AUDIT_POPULATION_READ", "SAMPLE_DESIGN_WRITE", "SAMPLE_DESIGN_READ", "SAMPLE_EXECUTE"}
	allowedTemplates := map[string]bool{"AUDIT_POPULATION_DESIGNER": true, "AUDIT_SAMPLE_DESIGNER": true, "AUDIT_SAMPLE_EXECUTOR": true}
	for _, a := range audit {
		if from := reg[a]; !strings.HasPrefix(from, "000084_") {
			t.Errorf("%s registered by %q, want migration 000084", a, from)
		}
		for _, g := range gr[a] {
			if !allowedTemplates[g.template] || !strings.HasPrefix(g.migration, "000084_") {
				t.Errorf("%s is granted by template %s in %s: audit permissions are deny-by-default", a, g.template, g.migration)
			}
		}
		for _, m := range ms {
			if !strings.HasPrefix(m.name, "000084_") && strings.Contains(m.text, "'"+a+"'") {
				t.Errorf("%s is mentioned by migration %s", a, m.name)
			}
		}
	}
	for _, g := range gr["SAMPLE_EXECUTE"] {
		for _, d := range []string{"SAMPLE_DESIGN_WRITE", "AUDIT_POPULATION_WRITE"} {
			for _, h := range gr[d] {
				if h.template == g.template {
					t.Errorf("template %s holds both SAMPLE_EXECUTE and %s", g.template, d)
				}
			}
		}
	}
}

// The seven S1/L17 actions (000094 + 000095) are registered, and no template grants them together with a broad action: the broad actions
// REGISTER_EVIDENCE_RECORD, CONTRACT_CREATE and CONTRACT_REVIEW_DECIDE must not implicitly confer them.
func TestApprovedS1ActionsAreRegisteredAndNotConferredByBroadActions(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	gr := grants(ms)
	broad := map[string]bool{"REGISTER_EVIDENCE_RECORD": true, "CONTRACT_CREATE": true, "CONTRACT_REVIEW_DECIDE": true}
	for _, n := range approvedS1Names {
		if _, ok := reg[n]; !ok {
			t.Errorf("%s is approved by directive S1 but not registered", n)
		}
		if len(gr[n]) == 0 {
			t.Errorf("%s has no template of its own", n)
		}
	}
	for _, m := range ms {
		for _, tpl := range tplRe.FindAllStringSubmatch(m.text, -1) {
			acts := quotedRe.FindAllStringSubmatch(tpl[3], -1)
			hasBroad, hasNew := false, false
			for _, a := range acts {
				if broad[a[1]] {
					hasBroad = true
				}
				for _, n := range approvedS1Names {
					if a[1] == n {
						hasNew = true
					}
				}
			}
			if hasBroad && hasNew {
				t.Errorf("template %s (migration %s) grants a broad action together with an S1 action", tpl[1], m.name)
			}
		}
	}
}

// The eight PROPOSED actions of migrations 000096 (tenant-wide containment) and 000097 (cap-table certification) are registered with the
// suggested tiers (suggestions only, not IAM-reviewed), each is granted only by its own templates, no template holds two privileged duties,
// and the per-entity CONTAINMENT_SWITCH_* and OWNERSHIP_SNAPSHOT_CERTIFY actions are not conferred together with them.
func TestProposedTenantWideContainmentAndCapTableCertificationActions(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	gr := grants(ms)
	proposed := map[string]string{
		"CONTAINMENT_TENANT_WIDE_REQUEST": "CRITICAL", "CONTAINMENT_TENANT_WIDE_APPROVE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_REVIEW": "CRITICAL",
		"CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_RESTORE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_READ": "STANDARD",
		"CAP_TABLE_CERTIFICATION_APPROVE": "CRITICAL", "CAP_TABLE_CERTIFICATION_REVOKE": "HIGH",
	}
	for n, tier := range proposed {
		mig, ok := reg[n]
		if !ok {
			t.Errorf("%s is not registered", n)
			continue
		}
		if !strings.HasPrefix(mig, "000096_") && !strings.HasPrefix(mig, "000097_") {
			t.Errorf("%s registered by %s, want 000096 or 000097", n, mig)
		}
		for _, m := range ms {
			for _, r := range rowRe.FindAllStringSubmatch(m.text, -1) {
				if r[1] == n && r[2] != "LEGACY" {
					t.Errorf("%s: unexpected naming %s", n, r[2])
				}
			}
		}
		if len(gr[n]) == 0 {
			t.Errorf("%s has no template of its own", n)
		}
		for _, g := range gr[n] {
			if !strings.HasPrefix(g.migration, "000096_") && !strings.HasPrefix(g.migration, "000097_") {
				t.Errorf("%s granted by template %s from migration %s", n, g.template, g.migration)
			}
		}
		// the tier is the suggested one, written beside the action row
		for _, m := range ms {
			if strings.HasPrefix(m.name, "000096_") || strings.HasPrefix(m.name, "000097_") {
				if strings.Contains(m.text, "('"+n+"',") && !strings.Contains(m.text, "'"+tier+"', 'PROPOSED") && !strings.Contains(m.text, "'LEGACY', '"+tier+"'") {
					t.Errorf("%s: tier %s not found in %s", n, tier, m.name)
				}
			}
		}
	}
	privileged := map[string]bool{}
	for n := range proposed {
		if n != "CONTAINMENT_TENANT_WIDE_READ" {
			privileged[n] = true
		}
	}
	other := []string{"CONTAINMENT_SWITCH_REQUEST", "CONTAINMENT_SWITCH_APPROVE", "CONTAINMENT_SWITCH_REVIEW", "CONTAINMENT_SWITCH_RESTORE", "CONTAINMENT_SWITCH_READ", "OWNERSHIP_SNAPSHOT_CERTIFY"}
	for _, m := range ms {
		for _, tpl := range tplRe.FindAllStringSubmatch(m.text, -1) {
			count, hasOther := 0, false
			for _, a := range quotedRe.FindAllStringSubmatch(tpl[3], -1) {
				if privileged[a[1]] {
					count++
				}
				for _, o := range other {
					if a[1] == o && (strings.HasPrefix(m.name, "000096_") || strings.HasPrefix(m.name, "000097_")) {
						hasOther = true
					}
				}
			}
			if count > 1 {
				t.Errorf("template %s (migration %s) holds %d privileged proposed duties", tpl[1], m.name, count)
			}
			if hasOther {
				t.Errorf("template %s (migration %s) mixes a proposed action with a per-entity or maker action", tpl[1], m.name)
			}
		}
	}
}

// Migration 000098 registers ten proposed actions deny-by-default: registered only there, with the suggested tier, in no role template version
// or bundle (so there is no OR fallback and no grant). Enforcement by a service is allowed (the enforced-is-registered test covers it) but grants are not.
func TestMigration000098ProposedActionsAreDenyByDefault(t *testing.T) {
	ms := upMigrations(t)
	reg := registered(ms)
	gr := grants(ms)
	var mig98 string
	for _, m := range ms {
		if strings.HasPrefix(m.name, "000098_") {
			mig98 = m.text
		}
	}
	if mig98 == "" {
		t.Fatal("migration 000098 not found")
	}
	for n, tier := range splitAliases098 {
		if m, ok := reg[n]; !ok || !strings.HasPrefix(m, "000098_") {
			t.Errorf("%s registered by %q, want 000098", n, m)
		}
		if !strings.Contains(mig98, "('"+n+"',") || !strings.Contains(mig98, "'LEGACY', '"+tier+"'") {
			t.Errorf("%s: row or tier %s not found in 000098", n, tier)
		}
		if g := gr[n]; len(g) > 0 {
			t.Errorf("%s is granted by template %v; it must be granted to nothing", n, g)
		}
	}
	for _, m := range ms {
		for _, tpl := range tplRe.FindAllStringSubmatch(m.text, -1) {
			for _, a := range quotedRe.FindAllStringSubmatch(tpl[3], -1) {
				if _, ok := splitAliases098[a[1]]; ok {
					t.Errorf("template %s (migration %s) lists proposed action %s", tpl[1], m.name, a[1])
				}
			}
		}
	}
}

// Migration 000099 (Q8) registers one PROPOSED action, OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE: registered only there, with the suggested
// tier, in no role template version or bundle (deny-by-default, no OR fallback), and distinct from the withdrawal request action.
func TestMigration000099WithdrawalReviewDecideIsDenyByDefault(t *testing.T) {
	const action = "OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE"
	ms := upMigrations(t)
	reg := registered(ms)
	if m, ok := reg[action]; !ok || !strings.HasPrefix(m, "000099_") {
		t.Fatalf("%s registered by %q, want 000099", action, m)
	}
	var mig99 string
	for _, m := range ms {
		if strings.HasPrefix(m.name, "000099_") {
			mig99 = m.text
		}
	}
	if !strings.Contains(mig99, "('"+action+"', 'LEGACY', 'HIGH',") || !strings.Contains(mig99, "PROPOSED") {
		t.Errorf("%s: row, tier HIGH or PROPOSED marker not found in 000099", action)
	}
	if g := grants(ms)[action]; len(g) > 0 {
		t.Errorf("%s is granted by template %v; it must be granted to nothing", action, g)
	}
	for _, m := range ms {
		for _, tpl := range tplRe.FindAllStringSubmatch(m.text, -1) {
			for _, a := range quotedRe.FindAllStringSubmatch(tpl[3], -1) {
				if a[1] == action {
					t.Errorf("template %s (migration %s) lists proposed action %s", tpl[1], m.name, action)
				}
			}
		}
	}
	// the legacy action is still registered and is a different name
	if _, ok := reg["OBLIGATION_DISPUTE_WITHDRAW"]; !ok {
		t.Error("legacy OBLIGATION_DISPUTE_WITHDRAW is no longer registered")
	}
}
