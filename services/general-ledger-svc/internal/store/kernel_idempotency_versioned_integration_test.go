package store_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// Tracker ID-10: the versioned creates (allocation rules, reconciliation tolerances, consolidation mappings) and the FX override
// request claim the caller's Idempotency-Key, so a retry after a lost response returns the version or request already made instead
// of adding another version of the same content (or a second pending request) for an approver to choose between.

func (e *kenv) countIn(t *testing.T, table, tenant string, where string, args ...any) int {
	t.Helper()
	q := `SELECT count(*) FROM ` + table + ` WHERE tenant_id::text = $1`
	if where != "" {
		q += ` AND ` + where
	}
	return e.count(t, q, append([]any{tenant}, args...)...)
}

func overLongKey() string {
	b := make([]byte, 256)
	for i := range b {
		b[i] = 'k'
	}
	return string(b)
}

func TestAllocationRule_IdempotencyKeyReplaysTheDraft(t *testing.T) {
	w := w2Setup(t)
	w.allocSetup(t)
	create := func(key, source string) (int, map[string]any) {
		return w.callKey("POST", "/v1/allocation-rules", w.tenant, "author", key, allocBody("KEYED", source, "headcount"))
	}

	st, first := create("rule-key-1", "6050")
	if st != http.StatusCreated || first["version"] != float64(1) || first["status"] != "DRAFT" {
		t.Fatalf("first: %d %v", st, first)
	}
	id := first["allocation_rule_id"]
	st, again := create("rule-key-1", "6050")
	if st != http.StatusOK || again["allocation_rule_id"] != id || again["version"] != float64(1) {
		t.Fatalf("retry: expected 200 with the first draft, got %d %v", st, again)
	}
	if n := w.countIn(t, "allocation_rules", w.tenant, "rule_code = 'KEYED'"); n != 1 {
		t.Fatalf("expected 1 version, found %d", n)
	}
	if n := w.countIn(t, "eventing_outbox", w.tenant, "event_type LIKE '%allocation-rule.created'"); n != 1 {
		t.Fatalf("expected 1 created event, found %d", n)
	}

	// a retry after the draft was approved shows it as it stands, and still creates nothing
	if st, b := w.call("POST", "/v1/allocation-rules/"+id.(string)+"/approve", w.tenant, "approver", nil); st != http.StatusOK {
		t.Fatalf("approve: %d %v", st, b)
	}
	if st, b := create("rule-key-1", "6050"); st != http.StatusOK || b["allocation_rule_id"] != id || b["status"] != "ACTIVE" {
		t.Fatalf("retry after approval: %d %v", st, b)
	}

	// the same key with another request is refused; a new key is a new version
	if st, b := create("rule-key-1", "6060"); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	if st, b := create("rule-key-2", "6050"); st != http.StatusCreated || b["version"] != float64(2) {
		t.Fatalf("new key: %d %v", st, b)
	}
	if st, _ := create("", "6050"); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	if st, _ := create(overLongKey(), "6050"); st != http.StatusBadRequest {
		t.Fatalf("over-long key: expected 400, got %d", st)
	}
	if n := w.countIn(t, "allocation_rules", w.tenant, "rule_code = 'KEYED'"); n != 2 {
		t.Fatalf("expected 2 versions (key-1, key-2), found %d", n)
	}
}

func TestReconciliationTolerance_IdempotencyKeyReplaysTheVersion(t *testing.T) {
	w := w2Setup(t)
	tol := func(key, warn string) (int, map[string]any) {
		return w.callKey("POST", "/v1/reconciliation-tolerances", w.tenant, "recon-admin", key,
			map[string]any{"reconciliation_type": "AR_GL", "match_amount": "1.00", "warning_amount": warn, "effective_from": "2026-01-01"})
	}

	st, first := tol("tol-key-1", "5.00")
	if st != http.StatusCreated || first["version"] != float64(1) {
		t.Fatalf("first: %d %v", st, first)
	}
	st, again := tol("tol-key-1", "5.00")
	if st != http.StatusOK || again["tolerance_rule_id"] != first["tolerance_rule_id"] || again["version"] != float64(1) || again["warning_amount"] != first["warning_amount"] {
		t.Fatalf("retry: expected 200 with the first version, got %d %v", st, again)
	}
	if n := w.countIn(t, "reconciliation_tolerances", w.tenant, ""); n != 1 {
		t.Fatalf("expected 1 version, found %d", n)
	}
	if n := w.countIn(t, "eventing_outbox", w.tenant, "event_type LIKE '%reconciliation.tolerance-set'"); n != 1 {
		t.Fatalf("expected 1 tolerance-set event, found %d", n)
	}
	if st, b := tol("tol-key-1", "6.00"); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	// a key already used by another command is refused, not replayed as this one
	if st, b := w.callKey("POST", "/v1/fx-rate-overrides", w.tenant, "dealer", "tol-key-1", map[string]any{"base_currency": "EUR", "quote_currency": "GBP", "rate": "0.86",
		"rate_type": "SPOT", "effective_at": "2026-03-10T08:00:00Z", "reason": "desk quote"}); st != http.StatusConflict {
		t.Fatalf("a tolerance's key on an FX override: expected 409, got %d %v", st, b)
	}
	if st, _ := tol("", "5.00"); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	if st, b := tol("tol-key-2", "5.00"); st != http.StatusCreated || b["version"] != float64(2) {
		t.Fatalf("new key: %d %v", st, b)
	}
	if n := w.countIn(t, "reconciliation_tolerances", w.tenant, ""); n != 2 {
		t.Fatalf("expected 2 versions, found %d", n)
	}
}

func TestFXOverride_IdempotencyKeyReplaysTheRequest(t *testing.T) {
	e := newKEnv(t)
	req := func(rate string) map[string]any {
		return map[string]any{"base_currency": "EUR", "quote_currency": "GBP", "rate": rate, "rate_type": "SPOT", "effective_at": "2026-03-10T08:00:00Z", "reason": "provider outage"}
	}
	st, first := e.callKey("POST", "/v1/fx-rate-overrides", e.tenant, "dealer", "fx-key-1", req("0.86"))
	if st != http.StatusCreated || first["status"] != "PENDING" {
		t.Fatalf("first: %d %v", st, first)
	}
	id := first["request_id"].(string)
	if st, b := e.callKey("POST", "/v1/fx-rate-overrides", e.tenant, "dealer", "fx-key-1", req("0.86")); st != http.StatusOK || b["request_id"] != id {
		t.Fatalf("retry: expected 200 with the first request, got %d %v", st, b)
	}
	if n := e.countIn(t, "fx_rate_override_requests", e.tenant, ""); n != 1 {
		t.Fatalf("expected 1 pending request, found %d", n)
	}
	// a retry after approval shows the decision and creates no second request (and no second rate)
	if st, b := e.call("POST", "/v1/fx-rate-overrides/"+id+"/approve", e.tenant, "treasurer", map[string]any{}); st != http.StatusOK {
		t.Fatalf("approve: %d %v", st, b)
	}
	if st, b := e.callKey("POST", "/v1/fx-rate-overrides", e.tenant, "dealer", "fx-key-1", req("0.86")); st != http.StatusOK || b["request_id"] != id || b["status"] != "APPROVED" {
		t.Fatalf("retry after approval: %d %v", st, b)
	}
	if n := e.countIn(t, "fx_rates", e.tenant, "override"); n != 1 {
		t.Fatalf("expected 1 override rate, found %d", n)
	}
	if st, b := e.callKey("POST", "/v1/fx-rate-overrides", e.tenant, "dealer", "fx-key-1", req("0.87")); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	if st, _ := e.callKey("POST", "/v1/fx-rate-overrides", e.tenant, "dealer", "", req("0.86")); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	if n := e.countIn(t, "fx_rate_override_requests", e.tenant, ""); n != 1 {
		t.Fatalf("refused requests must create nothing: %d", n)
	}
}

func TestConsolidationMapping_IdempotencyKeyReplaysTheVersion(t *testing.T) {
	c := consolSetup(t) // version 1 is in force
	path := "/v1/consolidation-groups/" + c.groupID + "/mappings"
	wide := map[string]any{"account_map": identity("1000", "1500", "2500", "3000", "4000", "4500", "5000", "6000", "7300"), "ic_roles": icRoles}
	narrow := map[string]any{"account_map": identity("1000", "1500", "2500", "3000", "4000", "4500", "5000"), "ic_roles": icRoles}
	put := func(key string, body map[string]any) (int, map[string]any) {
		return c.callKey("PUT", path, c.tenant, "group-finance", key, body)
	}

	if st, b := put("map-key-1", wide); st != http.StatusCreated || b["version"] != float64(2) {
		t.Fatalf("first: %d %v", st, b)
	}
	// without the claim a retry superseded version 2 with a copy of itself
	if st, b := put("map-key-1", wide); st != http.StatusOK || b["version"] != float64(2) || b["status"] != "ACTIVE" {
		t.Fatalf("retry: expected 200 with version 2, got %d %v", st, b)
	}
	// a retry is answered from the claim before the request is validated again: a group account deactivated since does not turn
	// the retry of a command that succeeded into a refusal (a new request with that account is refused)
	if err := c.exec(`UPDATE chart_of_accounts SET status='INACTIVE' WHERE tenant_id=$1::uuid AND account_code='7300'`, c.tenant); err != nil {
		t.Fatal(err)
	}
	if st, b := put("map-key-1", wide); st != http.StatusOK || b["version"] != float64(2) {
		t.Fatalf("retry after the chart changed: expected 200 with version 2, got %d %v", st, b)
	}
	if st, b := put("map-key-9", wide); st != http.StatusUnprocessableEntity {
		t.Fatalf("a new request naming the inactive account: expected 422, got %d %v", st, b)
	}
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2", c.groupID); n != 2 {
		t.Fatalf("expected versions 1 and 2, found %d", n)
	}
	if n := c.countIn(t, "eventing_outbox", c.tenant, "event_type LIKE '%consolidation-mapping.versioned'"); n != 2 {
		t.Fatalf("expected 2 versioned events (setup, key-1), found %d", n)
	}

	// a later version, then a late retry of the earlier one: it is shown SUPERSEDED and is not put back in force
	if st, b := put("map-key-2", narrow); st != http.StatusCreated || b["version"] != float64(3) {
		t.Fatalf("version 3: %d %v", st, b)
	}
	if st, b := put("map-key-1", wide); st != http.StatusOK || b["version"] != float64(2) || b["status"] != "SUPERSEDED" {
		t.Fatalf("late retry: %d %v", st, b)
	}
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2 AND status = 'ACTIVE' AND version = 3", c.groupID); n != 1 {
		t.Fatalf("version 3 must stay in force")
	}
	if st, b := put("map-key-1", narrow); st != http.StatusConflict {
		t.Fatalf("same key, other request: expected 409, got %d %v", st, b)
	}
	if st, _ := put("", wide); st != http.StatusBadRequest {
		t.Fatalf("no key: expected 400, got %d", st)
	}
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2", c.groupID); n != 3 {
		t.Fatalf("expected 3 versions, found %d", n)
	}

	// the group is part of the request: the same key and body on another group is another request, refused rather than answered
	// with the first group's mapping
	st, g2 := c.call("POST", "/v1/consolidation-groups", c.tenant, "group-finance", map[string]any{"group_code": "GRP2", "group_name": "Group 2", "parent_entity_id": c.group,
		"group_book_id": c.gBook, "presentation_currency": "GBP", "ic_tolerance": "2.00"})
	if st != http.StatusCreated {
		t.Fatalf("second group: %d %v", st, g2)
	}
	other := g2["group_id"].(string)
	if st, b := c.callKey("PUT", "/v1/consolidation-groups/"+other+"/mappings", c.tenant, "group-finance", "map-key-2", narrow); st != http.StatusConflict {
		t.Fatalf("a key used on one group, sent for another: expected 409, got %d %v", st, b)
	}
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2", other); n != 0 {
		t.Fatalf("the refused request wrote %d versions", n)
	}
}

// race sends n concurrent requests and checks that exactly one created and all got the same record.
func race(t *testing.T, n int, idField string, send func() (int, map[string]any)) {
	t.Helper()
	var wg sync.WaitGroup
	codes, ids := make([]int, n), make([]any, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, b := send()
			codes[i], ids[i] = st, b[idField]
		}(i)
	}
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		switch codes[i] {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("request %d: %d", i, codes[i])
		}
		if ids[i] == nil || ids[i] != ids[0] {
			t.Fatalf("request %d got %v, request 0 got %v", i, ids[i], ids[0])
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly one 201, got %d", created)
	}
}

func TestVersionedCreates_ConcurrentRetriesCreateOneVersion(t *testing.T) {
	w := w2Setup(t)
	w.allocSetup(t)
	race(t, 8, "allocation_rule_id", func() (int, map[string]any) {
		return w.callKey("POST", "/v1/allocation-rules", w.tenant, "author", "race-rule", allocBody("RACED", "6050", "headcount"))
	})
	if n := w.countIn(t, "allocation_rules", w.tenant, "rule_code = 'RACED'"); n != 1 {
		t.Fatalf("expected 1 allocation rule version, found %d", n)
	}
	race(t, 8, "tolerance_rule_id", func() (int, map[string]any) {
		return w.callKey("POST", "/v1/reconciliation-tolerances", w.tenant, "recon-admin", "race-tol",
			map[string]any{"reconciliation_type": "AP_GL", "match_amount": "1.00", "warning_amount": "5.00", "effective_from": "2026-01-01"})
	})
	if n := w.countIn(t, "reconciliation_tolerances", w.tenant, "reconciliation_type = 'AP_GL'"); n != 1 {
		t.Fatalf("expected 1 tolerance version, found %d", n)
	}
	race(t, 8, "request_id", func() (int, map[string]any) {
		return w.callKey("POST", "/v1/fx-rate-overrides", w.tenant, "dealer", "race-fx", map[string]any{"base_currency": "EUR", "quote_currency": "GBP", "rate": "0.86",
			"rate_type": "SPOT", "effective_at": "2026-03-10T08:00:00Z", "reason": "desk quote"})
	})
	if n := w.countIn(t, "fx_rate_override_requests", w.tenant, ""); n != 1 {
		t.Fatalf("expected 1 override request, found %d", n)
	}

	// the mapping claims after reading the next version, under the group lock: a concurrent retry must still supersede nothing
	c := consolSetup(t)
	race(t, 8, "version", func() (int, map[string]any) {
		return c.callKey("PUT", "/v1/consolidation-groups/"+c.groupID+"/mappings", c.tenant, "group-finance", "race-map",
			map[string]any{"account_map": identity("1000", "1500", "2500", "3000", "4000", "4500", "5000", "6000"), "ic_roles": icRoles})
	})
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2", c.groupID); n != 2 {
		t.Fatalf("expected versions 1 and 2, found %d", n)
	}
}

// loserReplays drives the concurrent-loser path deterministically. The goroutine race tests reach it only when the requests overlap,
// which timing does not guarantee. Here the claim of a second key is held in an open transaction, pointing at the record the first
// key created, with the same request hash: the request finds the key unclaimed (the claim is not committed), does its work, and
// blocks on the claim's primary key; the claim is then committed, so the request's own claim fails and it must replay that record.
func (e *kenv) loserReplays(t *testing.T, firstKey string, send func(key string) (int, map[string]any)) (int, map[string]any) {
	t.Helper()
	ctx := context.Background()
	var command, entity, hash string
	if err := e.admin.QueryRow(ctx, `SELECT command, account_code, request_hash FROM command_idempotency WHERE tenant_id::text = $1 AND idempotency_key = $2`,
		e.tenant, firstKey).Scan(&command, &entity, &hash); err != nil {
		t.Fatalf("claim of %s: %v", firstKey, err)
	}
	key := "loser-" + firstKey
	tx, err := e.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash) VALUES ($1::uuid, $2, $3, $4, $5)`,
		e.tenant, key, command, entity, hash); err != nil {
		t.Fatal(err)
	}
	type res struct {
		st int
		b  map[string]any
	}
	done := make(chan res, 1)
	go func() {
		st, b := send(key)
		done <- res{st, b}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int
		if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO command_idempotency%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("the request finished without reaching the claim: %d %v", r.st, r.b)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the request never blocked on the claim")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	return r.st, r.b
}

func TestEveryKeyedCommand_AConcurrentLoserReplaysTheWinner(t *testing.T) {
	w := w2Setup(t)
	w.allocSetup(t)
	w.post(t, "AR.INVOICE_ISSUED", "CUST-1", inv("120.00", "100.00", "20.00"))
	cases := []struct {
		name, idField string
		send          func(key string) (int, map[string]any)
	}{
		{"balance snapshot", "snapshot_id", func(k string) (int, map[string]any) { return w.snapshotKey(k, "AD_HOC") }},
		{"reconciliation run", "reconciliation_run_id", func(k string) (int, map[string]any) { return w.reconKey(k, "130.00") }},
		{"allocation rule", "allocation_rule_id", func(k string) (int, map[string]any) {
			return w.callKey("POST", "/v1/allocation-rules", w.tenant, "author", k, allocBody("LOSER", "6050", "headcount"))
		}},
		{"reconciliation tolerance", "tolerance_rule_id", func(k string) (int, map[string]any) {
			return w.callKey("POST", "/v1/reconciliation-tolerances", w.tenant, "recon-admin", k,
				map[string]any{"reconciliation_type": "AR_GL", "match_amount": "1.00", "warning_amount": "5.00", "effective_from": "2026-01-01"})
		}},
		{"FX override request", "request_id", func(k string) (int, map[string]any) {
			return w.callKey("POST", "/v1/fx-rate-overrides", w.tenant, "dealer", k, map[string]any{"base_currency": "EUR", "quote_currency": "GBP", "rate": "0.86",
				"rate_type": "SPOT", "effective_at": "2026-03-10T08:00:00Z", "reason": "desk quote"})
		}},
	}
	for _, c := range cases {
		st, first := c.send("first-" + c.idField)
		if st != http.StatusCreated {
			t.Fatalf("%s: first: %d %v", c.name, st, first)
		}
		st, got := w.loserReplays(t, "first-"+c.idField, c.send)
		if st != http.StatusOK || got[c.idField] != first[c.idField] {
			t.Fatalf("%s: the loser must replay the winner's record %v, got %d %v", c.name, first[c.idField], st, got)
		}
	}
	if n := w.countIn(t, "allocation_rules", w.tenant, "rule_code = 'LOSER'"); n != 1 {
		t.Fatalf("the loser wrote an allocation rule version: %d", n)
	}
	if n := w.countIn(t, "reconciliation_runs", w.tenant, ""); n != 1 {
		t.Fatalf("the loser wrote a reconciliation run: %d", n)
	}

	// the mapping claims after reading the next version, under the group lock: the loser must also supersede nothing
	c := consolSetup(t)
	put := func(k string) (int, map[string]any) {
		return c.callKey("PUT", "/v1/consolidation-groups/"+c.groupID+"/mappings", c.tenant, "group-finance", k,
			map[string]any{"account_map": identity("1000", "1500", "2500", "3000", "4000", "4500", "5000", "6000"), "ic_roles": icRoles})
	}
	if st, b := put("first-map"); st != http.StatusCreated || b["version"] != float64(2) {
		t.Fatalf("mapping: first: %d %v", st, b)
	}
	if st, b := c.loserReplays(t, "first-map", put); st != http.StatusOK || b["version"] != float64(2) || b["status"] != "ACTIVE" {
		t.Fatalf("mapping: the loser must replay version 2, got %d %v", st, b)
	}
	if n := c.countIn(t, "consolidation_mappings", c.tenant, "group_id::text = $2", c.groupID); n != 2 {
		t.Fatalf("the loser wrote a mapping version: %d", n)
	}
}
