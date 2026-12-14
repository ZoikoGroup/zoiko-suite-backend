package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ── fake general-ledger-svc: GET /v1/fx-rates with GL's from/to (inclusive) and limit ─────────────────────────

func fakeGL(t *testing.T, rows []glRate) (*httptest.Server, *int) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		from, _ := time.Parse(time.RFC3339Nano, q.Get("from"))
		to, _ := time.Parse(time.RFC3339Nano, q.Get("to"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		var out []glRate
		for _, x := range rows {
			if !x.EffectiveAt.Before(from) && !x.EffectiveAt.After(to) {
				out = append(out, x)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].EffectiveAt.After(out[j].EffectiveAt) })
		if len(out) > limit {
			out = out[:limit]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"rates": out, "total": len(out)})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// ── fake tenant-entity-registry-svc, enforcing the REF-03 rules the tool depends on ──────────────────────────

type obs struct {
	ID, Source, Base, Quote, Type, Date, Rate, Provider, IngestedBy, Status string
	NeedsIndependent                                                        bool
}

type set struct {
	ID, Name, Type, Date, Status, ApprovedBy string
	Members                                  []string
}

type fakeRegistry struct {
	*httptest.Server
	mu       sync.Mutex
	sources  map[string]map[string]string // id -> {code, class, status}
	obs      map[string]*obs
	sets     map[string]*set
	writes   int
	flagPair string // "BASE/QUOTE" ingested as a flagged (outlier) observation
	failGets bool
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	f := &fakeRegistry{sources: map[string]map[string]string{}, obs: map[string]*obs{}, sets: map[string]*set{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeRegistry) live(name, typ, date string) *set {
	for _, s := range f.sets {
		if s.Name == name && s.Type == typ && s.Date == date && s.Status == "APPROVED" {
			return s
		}
	}
	return nil
}

func problem(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "status": status, "detail": code})
}

func (f *fakeRegistry) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	who := r.Header.Get("X-Principal-Id")
	if r.Method != http.MethodGet {
		f.writes++
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	str := func(k string) string { s, _ := body[k].(string); return s }
	switch {
	case r.Method == "GET" && r.URL.Path == "/v1/fx/sources":
		items := []map[string]string{}
		for id, s := range f.sources {
			items = append(items, map[string]string{"source_id": id, "source_code": s["code"], "source_class": s["class"], "status": s["status"]})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case r.Method == "POST" && r.URL.Path == "/v1/fx/sources":
		id := uuid.NewString()
		f.sources[id] = map[string]string{"code": str("source_code"), "class": str("source_class"), "status": "APPROVED"}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"source_id": id, "source_code": str("source_code")})
	case r.Method == "GET" && r.URL.Path == "/v1/fx/rates":
		if f.failGets {
			problem(w, 503, "DEPENDENCY_UNAVAILABLE")
			return
		}
		q := r.URL.Query()
		if s := f.live(q.Get("set_name"), q.Get("rate_type"), q.Get("market_date")); s != nil {
			for _, id := range s.Members {
				o := f.obs[id]
				if o.Base == q.Get("base") && o.Quote == q.Get("quote") {
					_ = json.NewEncoder(w).Encode(map[string]any{"rate": o.Rate, "components": []map[string]any{{"set_id": s.ID}}})
					return
				}
			}
		}
		problem(w, 404, "FX_RATE_MISSING")
	case r.Method == "POST" && r.URL.Path == "/v1/fx/observations":
		for _, o := range f.obs { // replay by provider observation id
			if o.Provider == str("provider_observation_id") {
				_ = json.NewEncoder(w).Encode(map[string]any{"observation": map[string]any{"observation_id": o.ID, "status": o.Status}})
				return
			}
		}
		if str("payload_ref") == "" || str("observed_at") == "" {
			problem(w, 400, "VALIDATION_FAILED")
			return
		}
		o := &obs{ID: uuid.NewString(), Source: str("source_id"), Base: str("base_currency"), Quote: str("quote_currency"), Type: str("rate_type"),
			Date: str("market_date"), Rate: str("rate"), Provider: str("provider_observation_id"), IngestedBy: who, Status: "VALIDATED"}
		if o.Base+"/"+o.Quote == f.flagPair {
			o.Status, o.NeedsIndependent = "OBSERVED", true
		}
		f.obs[o.ID] = o
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"observation": map[string]any{"observation_id": o.ID, "status": o.Status, "needs_independent_approval": o.NeedsIndependent}})
	case r.Method == "POST" && r.URL.Path == "/v1/fx/rate-sets":
		name, typ, date := str("set_name"), str("rate_type"), str("market_date")
		var members []string
		for _, m := range body["observation_ids"].([]any) {
			members = append(members, m.(string))
		}
		if str("evidence_ref") == "" {
			problem(w, 400, "VALIDATION_FAILED")
			return
		}
		for _, id := range members {
			if o := f.obs[id]; o.IngestedBy == who {
				problem(w, 403, "SOD_DENIED") // stricter than REF-03 (which checks only flagged rates): the tool must never self-approve
				return
			}
		}
		if sup := str("supersedes_set_id"); sup != "" {
			f.sets[sup].Status = "SUPERSEDED"
		} else if f.live(name, typ, date) != nil {
			problem(w, 409, "DUPLICATE_CANDIDATE")
			return
		}
		s := &set{ID: uuid.NewString(), Name: name, Type: typ, Date: date, Status: "APPROVED", ApprovedBy: who, Members: members}
		f.sets[s.ID] = s
		for _, id := range members {
			f.obs[id].Status = "APPROVED"
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"set_id": s.ID, "status": s.Status})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/fx/rate-sets/"):
		s := f.sets[strings.TrimPrefix(r.URL.Path, "/v1/fx/rate-sets/")]
		if s == nil {
			problem(w, 404, "NOT_FOUND")
			return
		}
		mem := []map[string]string{}
		for _, id := range s.Members {
			mem = append(mem, map[string]string{"observation_id": id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"set_id": s.ID, "status": s.Status, "members": mem})
	default:
		problem(w, 404, "NOT_FOUND")
	}
}

// seed puts an approved observation into a live set, as if REF-03 already had it.
func (f *fakeRegistry) seed(base, quote, typ, date, rate string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := &obs{ID: uuid.NewString(), Base: base, Quote: quote, Type: typ, Date: date, Rate: rate, IngestedBy: "someone", Status: "APPROVED"}
	f.obs[o.ID] = o
	s := f.live("DEFAULT", typ, date)
	if s == nil {
		s = &set{ID: uuid.NewString(), Name: "DEFAULT", Type: typ, Date: date, Status: "APPROVED"}
		f.sets[s.ID] = s
	}
	s.Members = append(s.Members, o.ID)
	return s.ID
}

func (f *fakeRegistry) rate(base, quote, typ, date string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.live("DEFAULT", typ, date); s != nil {
		for _, id := range s.Members {
			if o := f.obs[id]; o.Base == base && o.Quote == quote {
				return o.Rate
			}
		}
	}
	return ""
}

func run(t *testing.T, gl, reg string, apply bool, extra ...string) (*migration, error) {
	t.Helper()
	args := []string{"--tenant", "t-1", "--entity", "le-1", "--maker", "maker-1", "--checker", "checker-1",
		"--gl-url", gl, "--registry-url", reg, "--from", "2026-01-01", "--to", "2026-12-31",
		"--source", "ECB=CENTRAL_BANK", "--source", "BANK=PROVIDER"}
	if apply {
		args = append(args, "--apply", "--evidence-ref", "CHG-1")
	}
	cfg, tenant, _, _, err := configure(append(args, extra...), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	m := &migration{c: newClient(5*time.Second, tenant, "run-1"), cfg: cfg, now: time.Now,
		rep: report{Counts: map[string]int{}}, sets: map[string]string{}}
	return m, m.run(context.Background())
}

func sample() []glRate {
	return []glRate{
		row("eur-s", "EUR", "USD", "SPOT", "1.105", "2026-09-15", "ECB", t0),
		row("eur-t", "EUR", "USD", "TRANSACTION", "1.1050", "2026-09-15", "BANK", t0),
		row("gbp-s", "GBP", "USD", "SPOT", "1.299", "2026-09-15", "ECB", t0),
		row("gbp-t", "GBP", "USD", "TRANSACTION", "1.3", "2026-09-15", "BANK", t0),
		row("jpy", "USD", "JPY", "SPOT", "150", "2026-09-15", "ECB", t0),
		row("chf-c", "CHF", "USD", "CLOSING", "1.18", "2026-09-30", "ECB", t0.AddDate(0, 0, 15)),
	}
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestMigrate_DryRunWritesNothing(t *testing.T) {
	gl, _ := fakeGL(t, sample())
	reg := newFakeRegistry(t)
	m, err := run(t, gl.URL, reg.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if reg.writes != 0 {
		t.Fatalf("a dry run wrote %d times", reg.writes)
	}
	if m.rep.Counts["would_ingest"] != 3 || m.rep.Counts[FindGLTypeConflict] != 1 {
		t.Fatalf("counts %v", m.rep.Counts)
	}
}

func TestMigrate_ApplyThenRerunIsANoOp(t *testing.T) {
	gl, _ := fakeGL(t, sample())
	reg := newFakeRegistry(t)
	m, err := run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.rep.Counts[FindIngested] != 3 || m.rep.Counts[FindApproved] != 2 || m.rep.Counts[FindGLTypeConflict] != 1 {
		t.Fatalf("counts %v", m.rep.Counts)
	}
	// Migrated values are exactly GL's; the conflicting GBP/USD is not migrated at all.
	if reg.rate("EUR", "USD", "SPOT", "2026-09-15") != "1.105" || reg.rate("USD", "JPY", "SPOT", "2026-09-15") != "150" ||
		reg.rate("CHF", "USD", "CLOSING", "2026-09-30") != "1.18" || reg.rate("GBP", "USD", "SPOT", "2026-09-15") != "" {
		t.Fatal("REF-03 does not hold exactly the migratable rates")
	}
	for _, s := range reg.sets {
		if s.ApprovedBy != "checker-1" {
			t.Errorf("set approved by %s; the checker approves", s.ApprovedBy)
		}
	}
	for _, o := range reg.obs {
		if o.IngestedBy != "maker-1" || !strings.HasPrefix(o.Provider, "gl:") {
			t.Errorf("observation %+v: ingested by the maker with GL lineage expected", o)
		}
	}

	writes := reg.writes
	m, err = run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if reg.writes != writes || m.rep.Counts[FindAlreadyPresent] != 3 {
		t.Fatalf("a re-run must write nothing: %d writes, counts %v", reg.writes-writes, m.rep.Counts)
	}
}

// A live set already holding other pairs for the type and date is superseded with its members kept.
func TestMigrate_ExistingLiveSetIsSupersededNotDuplicated(t *testing.T) {
	gl, _ := fakeGL(t, []glRate{
		row("eur", "EUR", "USD", "SPOT", "1.105", "2026-09-15", "ECB", t0),
		row("cad", "CAD", "USD", "SPOT", "0.74", "2026-09-15", "ECB", t0),
	})
	reg := newFakeRegistry(t)
	old := reg.seed("EUR", "USD", "SPOT", "2026-09-15", "1.105")
	reg.seed("AUD", "USD", "SPOT", "2026-09-15", "0.66")
	m, err := run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if reg.sets[old].Status != "SUPERSEDED" {
		t.Fatal("the live set must be superseded")
	}
	if reg.rate("AUD", "USD", "SPOT", "2026-09-15") != "0.66" || reg.rate("CAD", "USD", "SPOT", "2026-09-15") != "0.74" ||
		reg.rate("EUR", "USD", "SPOT", "2026-09-15") != "1.105" {
		t.Fatal("the new set must hold the old members and the new rate")
	}
	if m.rep.Counts[FindAlreadyPresent] != 1 || m.rep.Counts[FindIngested] != 1 {
		t.Fatalf("counts %v", m.rep.Counts)
	}
}

// A live set the tool cannot find (it holds none of the migrated pairs) is reported; --supersede names it.
func TestMigrate_UnknownLiveSetReportedThenSupersededOnRequest(t *testing.T) {
	gl, _ := fakeGL(t, []glRate{row("cad", "CAD", "USD", "SPOT", "0.74", "2026-09-15", "ECB", t0)})
	reg := newFakeRegistry(t)
	other := reg.seed("AUD", "USD", "SPOT", "2026-09-15", "0.66")
	m, err := run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.rep.Counts[FindLiveSetUnknown] != 1 || reg.rate("CAD", "USD", "SPOT", "2026-09-15") != "" {
		t.Fatalf("counts %v", m.rep.Counts)
	}
	m, err = run(t, gl.URL, reg.URL, true, "--supersede", "SPOT:2026-09-15="+other)
	if err != nil {
		t.Fatal(err)
	}
	if reg.rate("CAD", "USD", "SPOT", "2026-09-15") != "0.74" || reg.rate("AUD", "USD", "SPOT", "2026-09-15") != "0.66" {
		t.Fatalf("superseding on request failed: %v", m.rep.Counts)
	}
}

func TestMigrate_RegistryDifferenceIsAConflictNotAnOverwrite(t *testing.T) {
	gl, _ := fakeGL(t, []glRate{row("eur", "EUR", "USD", "SPOT", "1.105", "2026-09-15", "ECB", t0)})
	reg := newFakeRegistry(t)
	reg.seed("EUR", "USD", "SPOT", "2026-09-15", "1.2")
	m, err := run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.rep.Counts[FindRegistryConflict] != 1 || reg.rate("EUR", "USD", "SPOT", "2026-09-15") != "1.2" || reg.writes != 0 {
		t.Fatalf("REF-03's value must stay: counts %v writes %d", m.rep.Counts, reg.writes)
	}
}

func TestMigrate_FlaggedObservationLeftForAnApprover(t *testing.T) {
	gl, _ := fakeGL(t, []glRate{
		row("eur", "EUR", "USD", "SPOT", "1.105", "2026-09-15", "ECB", t0),
		row("try", "TRY", "USD", "SPOT", "0.03", "2026-09-15", "ECB", t0),
	})
	reg := newFakeRegistry(t)
	reg.flagPair = "TRY/USD"
	m, err := run(t, gl.URL, reg.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.rep.Counts[FindFlagged] != 1 || reg.rate("TRY", "USD", "SPOT", "2026-09-15") != "" || reg.rate("EUR", "USD", "SPOT", "2026-09-15") != "1.105" {
		t.Fatalf("counts %v", m.rep.Counts)
	}
}

func TestMigrate_RegistryUnavailableWritesNothing(t *testing.T) {
	gl, _ := fakeGL(t, sample())
	reg := newFakeRegistry(t)
	reg.failGets = true
	_, err := run(t, gl.URL, reg.URL, true)
	if err == nil || reg.writes != 0 {
		t.Fatalf("err=%v writes=%d", err, reg.writes)
	}
}

// GL's list has no cursor: a full page is split until no window is full, so nothing is lost.
func TestMigrate_ReadsEveryGLRateAcrossFullPages(t *testing.T) {
	var rows []glRate
	for i := 0; i < 2500; i++ {
		eff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
		rows = append(rows, row(fmt.Sprint("r", i), "EUR", "USD", "SPOT", "1.1", eff.Format("2006-01-02"), "ECB", eff))
	}
	gl, calls := fakeGL(t, rows)
	m := &migration{c: newClient(5*time.Second, "t-1", "run"), cfg: config{glURL: gl.URL, maker: actor{"maker-1", "le-1"},
		from: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), to: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}}
	got, err := m.readGL(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2500 || *calls < 3 {
		t.Fatalf("read %d rows in %d calls, want all 2500 over several windows", len(got), *calls)
	}
}

func TestConfigure_Guards(t *testing.T) {
	base := []string{"--tenant", "t", "--entity", "e", "--maker", "m", "--from", "2026-01-01"}
	for name, extra := range map[string][]string{
		"self approval":    {"--apply", "--checker", "m", "--evidence-ref", "x"},
		"no checker":       {"--apply", "--evidence-ref", "x"},
		"no evidence":      {"--apply", "--checker", "c"},
		"bad source class": {"--source", "ECB=BANKISH"},
		"bad supersede":    {"--supersede", "SPOT:2026-09-15=not-a-uuid"},
		"no from":          nil,
	} {
		args := append([]string(nil), base...)
		if name == "no from" {
			args = args[:6]
		}
		if _, _, _, _, err := configure(append(args, extra...), time.Now()); err == nil {
			t.Errorf("%s: expected a refusal", name)
		}
	}
	if _, _, _, _, err := configure(append(base, "--apply", "--checker", "c", "--evidence-ref", "CHG-1", "--source", "ECB=central_bank"), time.Now()); err != nil {
		t.Errorf("a valid apply was refused: %v", err)
	}
}
