package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"time"
)

// glPageLimit is GET /v1/fx-rates' maximum page. The endpoint has no cursor, so a window that comes back full is
// split until none does: a full page is never read as "everything".
const glPageLimit = 1000

// minWindow bounds the splitting; a second that still holds a full page is refused rather than truncated.
const minWindow = time.Second

type config struct {
	glURL, registryURL string
	maker, checker     actor
	sourceClass        map[string]string
	setName            string
	evidenceRef        string
	supersede          map[string]string // "TYPE:DATE" -> live set id named by the operator
	from, to           time.Time
	apply              bool
}

type migration struct {
	c    *apiClient
	cfg  config
	now  func() time.Time
	rep  report
	sets map[string]string // "TYPE:DATE" -> live REF-03 set id, learnt from rates already present
}

type report struct {
	RunID      string         `json:"run_id"`
	Tenant     string         `json:"tenant_id"`
	Applied    bool           `json:"applied"`
	GLRows     int            `json:"gl_rows_read"`
	Candidates int            `json:"candidates"`
	Counts     map[string]int `json:"counts"`
	Findings   []Finding      `json:"findings"`
}

func (m *migration) add(f Finding) {
	m.rep.Findings = append(m.rep.Findings, f)
	m.rep.Counts[f.Kind]++
}

// ── read GL ─────────────────────────────────────────────────────────────────────

func (m *migration) readGL(ctx context.Context) ([]glRate, error) {
	var all []glRate
	var walk func(from, to time.Time) error
	walk = func(from, to time.Time) error {
		q := url.Values{}
		q.Set("from", from.UTC().Format(time.RFC3339Nano))
		q.Set("to", to.UTC().Format(time.RFC3339Nano))
		q.Set("limit", fmt.Sprint(glPageLimit))
		var page struct {
			Rates []glRate `json:"rates"`
		}
		if err := m.c.do(ctx, m.cfg.maker, "GET", m.cfg.glURL+"/v1/fx-rates?"+q.Encode(), nil, "", &page); err != nil {
			return err
		}
		if len(page.Rates) < glPageLimit {
			all = append(all, page.Rates...)
			return nil
		}
		if to.Sub(from) <= minWindow {
			return fmt.Errorf("more than %d GL rates take effect between %s and %s; refusing to read a truncated page", glPageLimit, from, to)
		}
		// Both bounds are inclusive in GL's query, so the halves must not share an instant.
		mid := from.Add(to.Sub(from) / 2)
		if err := walk(from, mid); err != nil {
			return err
		}
		return walk(mid.Add(time.Nanosecond), to)
	}
	if err := walk(m.cfg.from, m.cfg.to); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := all[:0]
	for _, r := range all {
		if !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	return out, nil
}

// ── ask REF-03 what it already holds ────────────────────────────────────────────

type registryRate struct {
	Rate       string `json:"rate"`
	Components []struct {
		SetID string `json:"set_id"`
	} `json:"components"`
}

// classify splits candidates into those REF-03 lacks (to ingest) and reports the rest. Any registry error stops the
// run before a single write.
func (m *migration) classify(ctx context.Context, cands []candidate) ([]candidate, error) {
	var todo []candidate
	failed := false
	for _, c := range cands {
		q := url.Values{}
		q.Set("base", c.Base)
		q.Set("quote", c.Quote)
		q.Set("rate_type", c.RegType)
		q.Set("market_date", c.Date)
		q.Set("set_name", m.cfg.setName)
		var rr registryRate
		err := m.c.do(ctx, m.cfg.maker, "GET", m.cfg.registryURL+"/v1/fx/rates?"+q.Encode(), nil, "", &rr)
		if st, code := apiStatus(err); st == 404 && code == "FX_RATE_MISSING" {
			todo = append(todo, c)
			continue
		}
		if err != nil {
			m.add(c.finding(FindRegistryError, err.Error()))
			failed = true
			continue
		}
		if len(rr.Components) > 0 && rr.Components[0].SetID != "" {
			m.sets[c.RegType+":"+c.Date] = rr.Components[0].SetID
		}
		v, ok := new(big.Rat).SetString(rr.Rate)
		if ok && v.Cmp(c.Value) == 0 {
			m.add(c.finding(FindAlreadyPresent, ""))
		} else {
			m.add(c.finding(FindRegistryConflict, "REF-03 holds "+rr.Rate+" in its live set; correcting it is a decision for its approvers, not a migration"))
		}
	}
	if failed {
		return nil, fmt.Errorf("REF-03 could not be asked about every rate; nothing was written")
	}
	return todo, nil
}

// ── apply ───────────────────────────────────────────────────────────────────────

type fxSource struct {
	SourceID    string `json:"source_id"`
	SourceCode  string `json:"source_code"`
	SourceClass string `json:"source_class"`
	Status      string `json:"status"`
}

// ensureSources finds or registers one REF-03 source per GL source used, by source_code. A source registered with a
// different class, or withdrawn, stops the run: the tool never relabels a source.
func (m *migration) ensureSources(ctx context.Context, todo []candidate) (map[string]string, error) {
	var list struct {
		Items []fxSource `json:"items"`
	}
	if err := m.c.do(ctx, m.cfg.maker, "GET", m.cfg.registryURL+"/v1/fx/sources", nil, "", &list); err != nil {
		return nil, err
	}
	byCode := map[string]fxSource{}
	for _, s := range list.Items {
		byCode[s.SourceCode] = s
	}
	ids := map[string]string{}
	for _, c := range todo {
		name := c.Chosen.Source
		if _, done := ids[name]; done {
			continue
		}
		code := sourceCode(name)
		class := m.cfg.sourceClass[name]
		if s, ok := byCode[code]; ok {
			if s.SourceClass != class || s.Status != "APPROVED" {
				return nil, fmt.Errorf("REF-03 source %s exists as %s/%s, not an approved %s source; resolve it before migrating", code, s.SourceClass, s.Status, class)
			}
			ids[name] = s.SourceID
			continue
		}
		var s fxSource
		body := map[string]any{"source_code": code, "name": "Migrated from general-ledger-svc source " + name, "source_class": class, "timezone": "UTC",
			"correlation_id": m.c.runID}
		if err := m.c.do(ctx, m.cfg.maker, "POST", m.cfg.registryURL+"/v1/fx/sources", body, idemKey("source", m.c.tenant, code), &s); err != nil {
			return nil, err
		}
		ids[name] = s.SourceID
	}
	return ids, nil
}

// sourceCode is the REF-03 source_code for a GL source: the same name, which REF-03 caps at 40 characters.
func sourceCode(glSource string) string {
	if len(glSource) > 40 {
		return glSource[:40]
	}
	return glSource
}

type ingestOutcome struct {
	Observation struct {
		ObservationID    string `json:"observation_id"`
		Status           string `json:"status"`
		Manual           bool   `json:"manual"`
		Outlier          bool   `json:"outlier"`
		NeedsIndependent bool   `json:"needs_independent_approval"`
	} `json:"observation"`
}

// payloadHash is the SHA-256 of the GL row the observation was migrated from, so REF-03 keeps the lineage.
func payloadHash(r glRate) string {
	raw, _ := json.Marshal([]string{r.ID, r.Base, r.Quote, r.Rate, r.RateType, r.RateDate, r.EffectiveAt.UTC().Format(time.RFC3339Nano), r.Source, r.SourceRateID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (m *migration) ingest(ctx context.Context, c candidate, sourceID string) (string, bool, error) {
	r := c.Chosen
	observed := r.EffectiveAt
	if observed.IsZero() || observed.After(m.now()) {
		observed = r.IngestedAt
	}
	body := map[string]any{
		"source_id": sourceID, "base_currency": c.Base, "quote_currency": c.Quote, "rate_type": c.RegType, "rate": r.Rate,
		"market_date": c.Date, "observed_at": observed.UTC(), "provider_observation_id": "gl:" + r.ID,
		"payload_ref": "general-ledger-svc:fx_rates/" + r.ID, "payload_hash": payloadHash(r),
		"reason":         "FX cutover 3c: migrated from general-ledger-svc (GL rate type " + r.RateType + ", source rate id " + r.SourceRateID + ")",
		"correlation_id": m.c.runID,
	}
	var out ingestOutcome
	if err := m.c.do(ctx, m.cfg.maker, "POST", m.cfg.registryURL+"/v1/fx/observations", body, idemKey("observe", m.c.tenant, r.ID), &out); err != nil {
		return "", false, err
	}
	o := out.Observation
	flagged := o.Status == "OBSERVED" || o.NeedsIndependent || o.Manual || o.Outlier
	return o.ObservationID, flagged, nil
}

type rateSet struct {
	SetID   string `json:"set_id"`
	Status  string `json:"status"`
	Members []struct {
		ObservationID string `json:"observation_id"`
	} `json:"members"`
}

// approve puts the ingested observations of one REF-03 type and date into the live set, as the checker. A live set
// already there is superseded by one holding its members and the new ones; REF-03 allows one live set per name,
// type and date.
func (m *migration) approve(ctx context.Context, regType, date string, obsIDs []string) (string, error) {
	members := append([]string(nil), obsIDs...)
	setKey := regType + ":" + date
	supersedes := m.cfg.supersede[setKey]
	if supersedes == "" {
		supersedes = m.sets[setKey]
	}
	if supersedes != "" {
		var live rateSet
		if err := m.c.do(ctx, m.cfg.checker, "GET", m.cfg.registryURL+"/v1/fx/rate-sets/"+url.PathEscape(supersedes), nil, "", &live); err != nil {
			return "", err
		}
		for _, mem := range live.Members {
			members = append(members, mem.ObservationID)
		}
	}
	sort.Strings(members)
	body := map[string]any{"set_name": m.cfg.setName, "rate_type": regType, "market_date": date, "observation_ids": members,
		"evidence_ref": m.cfg.evidenceRef, "correlation_id": m.c.runID}
	if supersedes != "" {
		body["supersedes_set_id"] = supersedes
	}
	var set rateSet
	err := m.c.do(ctx, m.cfg.checker, "POST", m.cfg.registryURL+"/v1/fx/rate-sets", body,
		idemKey("approve", m.c.tenant, m.cfg.setName, regType, date, supersedes, strings.Join(members, ",")), &set)
	return set.SetID, err
}

func (m *migration) run(ctx context.Context) error {
	rows, err := m.readGL(ctx)
	if err != nil {
		return fmt.Errorf("reading GL rates: %w", err)
	}
	m.rep.GLRows = len(rows)
	cands, findings := plan(rows, m.cfg.sourceClass)
	m.rep.Candidates = len(cands)
	for _, f := range findings {
		m.add(f)
	}
	todo, err := m.classify(ctx, cands)
	if err != nil {
		return err
	}
	if !m.cfg.apply {
		for _, c := range todo {
			m.add(c.finding("would_ingest", "source "+c.Chosen.Source))
		}
		return nil
	}
	if len(todo) == 0 {
		return nil
	}
	sources, err := m.ensureSources(ctx, todo)
	if err != nil {
		return err
	}
	byDay := map[string][]string{}
	var days []string
	for _, c := range todo {
		id, flagged, err := m.ingest(ctx, c, sources[c.Chosen.Source])
		if err != nil {
			return fmt.Errorf("ingesting %s: %w", c.key(), err)
		}
		if flagged {
			m.add(c.finding(FindFlagged, "observation "+id+": REF-03 flagged it (manual or outlier); an approver must add it with an override reason"))
			continue
		}
		m.add(c.finding(FindIngested, "observation "+id))
		k := c.RegType + ":" + c.Date
		if byDay[k] == nil {
			days = append(days, k)
		}
		byDay[k] = append(byDay[k], id)
	}
	sort.Strings(days)
	for _, k := range days {
		regType, date, _ := strings.Cut(k, ":")
		setID, err := m.approve(ctx, regType, date, byDay[k])
		if st, _ := apiStatus(err); st == 409 && m.sets[k] == "" && m.cfg.supersede[k] == "" {
			m.add(Finding{Kind: FindLiveSetUnknown, RegistryType: regType, MarketDate: date,
				Detail: "a live " + m.cfg.setName + " set exists for this type and date but holds none of the migrated pairs; re-run with --supersede " + k + "=<set_id>"})
			continue
		}
		if err != nil {
			return fmt.Errorf("approving the %s set for %s: %w", regType, date, err)
		}
		m.add(Finding{Kind: FindApproved, RegistryType: regType, MarketDate: date, Detail: fmt.Sprintf("set %s, %d observation(s) added", setID, len(byDay[k]))})
	}
	return nil
}
