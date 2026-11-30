package store

// Per-event read paths for the console's Audit Event Store page:
//
//   - GetEvent returns one event with the result of each integrity check
//     behind it, so an investigator can see which check passed or failed rather
//     than only the page-level hash_chain_valid verdict on GET /v1/events.
//   - EventsSummary returns tenant-scoped aggregates (events per day, busiest
//     producers and event types, integrity counts) that the page's KPIs and
//     chart read, instead of the console downloading and counting events.
//
// Both are READ-ONLY. Neither writes, neither changes how events are ingested,
// and neither returns another tenant's data: the event itself is read under the
// tenant's row-level security, and the global chain is consulted (under
// app.platform_scope, because an event's predecessor may belong to another
// tenant) only to produce booleans and a sequence number.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/audit-event-store-svc/internal/domain"
)

// summaryIntegrityCap bounds how many of a window's newest events a summary
// re-checks. Re-hashing is the expensive part of a summary; the cap keeps the
// call predictable. IntegritySummary.Truncated reports when it applied.
const summaryIntegrityCap = 50000

// summaryTopN is how many producers / event types a summary lists.
const summaryTopN = 10

// fillDerivedFields lifts the conventional fields the console shows out of an
// event's payload. Events whose payload does not carry them leave them empty;
// nothing is invented.
func fillDerivedFields(rec *domain.AuditEventRecord) {
	rec.ID = rec.EventID
	rec.Action = rec.EventType
	rec.Timestamp = rec.StoredAt.UTC().Format(time.RFC3339)
	rec.HashSignature = rec.PayloadHash
	if len(rec.Payload) == 0 {
		return
	}
	var pMap map[string]interface{}
	if json.Unmarshal(rec.Payload, &pMap) != nil {
		return
	}
	rec.Metadata = pMap
	if d, ok := pMap["domain"].(string); ok {
		rec.Domain = d
	}
	if r, ok := pMap["resource"].(string); ok {
		rec.Resource = r
	}
	if rid, ok := pMap["resource_id"].(string); ok {
		rec.ResourceID = rid
	}
	if s, ok := pMap["status"].(string); ok {
		rec.Status = s
	}
	if pn, ok := pMap["principal_name"].(string); ok {
		rec.PrincipalName = pn
	}
}

// classifyIntegrity turns the two underlying checks into one verdict.
// payloadOK is nil when the row's hash scheme does not allow the payload to be
// re-derived (a legacy row).
func classifyIntegrity(payloadOK *bool, linkOK bool) domain.EventIntegrityStatus {
	switch {
	case (payloadOK != nil && !*payloadOK) || !linkOK:
		return domain.IntegrityFailed
	case payloadOK != nil:
		return domain.IntegrityVerified
	default:
		return domain.IntegrityLinkedOnly
	}
}

// fillDays returns one DayCount per UTC calendar day from the day of `from`
// through the day of `to`, inclusive, zero-filled, so a chart never has to guess
// at days on which nothing happened.
func fillDays(from, to time.Time, counts map[string]int64) []domain.DayCount {
	day := time.Date(from.UTC().Year(), from.UTC().Month(), from.UTC().Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(to.UTC().Year(), to.UTC().Month(), to.UTC().Day(), 0, 0, 0, 0, time.UTC)
	out := make([]domain.DayCount, 0, 16)
	for n := 0; !day.After(last) && n < 400; n++ {
		key := day.Format("2006-01-02")
		out = append(out, domain.DayCount{Date: key, Count: counts[key]})
		day = day.AddDate(0, 0, 1)
	}
	return out
}

// ── PostgreSQL ────────────────────────────────────────────────────────────────

// GetEvent returns one event for the tenant, with its integrity result.
func (s *PgStore) GetEvent(ctx context.Context, tenantID, eventID string) (*domain.EventDetail, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantRequired
	}

	var rec domain.AuditEventRecord
	var prevHash string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
			return fmt.Errorf("set tenant context: %w", err)
		}
		err := tx.QueryRow(ctx, `
			SELECT event_id, event_type, tenant_id, legal_entity_id,
			       COALESCE(principal_id, ''), source_service, schema_version,
			       payload, stored_at, COALESCE(correlation_id, ''),
			       COALESCE(causation_id, ''), COALESCE(sequence_number, 0),
			       COALESCE(payload_hash, ''), COALESCE(previous_event_hash, '')
			FROM audit_events
			WHERE event_id = $1 AND tenant_id = $2`, eventID, tenantID).Scan(
			&rec.EventID, &rec.EventType, &rec.TenantID, &rec.LegalEntityID,
			&rec.PrincipalID, &rec.SourceService, &rec.SchemaVersion,
			&rec.Payload, &rec.StoredAt, &rec.CorrelationID,
			&rec.CausationID, &rec.SequenceNumber,
			&rec.PayloadHash, &prevHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrEventNotFound
		}
		return err
	})
	if err != nil {
		if errors.Is(err, domain.ErrEventNotFound) {
			return nil, domain.ErrEventNotFound
		}
		return nil, fmt.Errorf("get audit event: %w", err)
	}
	rec.PreviousHash = prevHash
	fillDerivedFields(&rec)

	integrity, err := s.eventIntegrity(ctx, rec.EventID, rec.SequenceNumber)
	if err != nil {
		return nil, fmt.Errorf("check audit event integrity: %w", err)
	}
	return &domain.EventDetail{AuditEventRecord: rec, Integrity: integrity}, nil
}

// eventIntegrity runs the per-event checks under platform scope: the event's
// predecessor may belong to another tenant, so it cannot be read under the
// caller's tenant. Only booleans and the predecessor's sequence number leave.
func (s *PgStore) eventIntegrity(ctx context.Context, eventID string, seq int64) (domain.EventIntegrity, error) {
	out := domain.EventIntegrity{CheckedAt: time.Now().UTC(), PreviousLinkMatches: true}
	if seq <= 0 {
		// Predates the hash chain (sequence_number was added in migration
		// 000002): there is nothing to link, and nothing is claimed.
		out.Status = domain.IntegrityLinkedOnly
		return out, nil
	}

	var scheme *string
	var payloadOK *bool
	var linkOK bool
	var predSeq *int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
			return fmt.Errorf("set platform scope: %w", err)
		}
		return tx.QueryRow(ctx, `
			SELECT e.payload_hash_scheme,
			       CASE WHEN e.payload_hash_scheme = $2
			            THEN e.payload_hash = encode(sha256(convert_to(e.payload::text, 'UTF8')), 'hex')
			       END,
			       ((e.sequence_number = 1 AND e.previous_event_hash IS NULL)
			        OR EXISTS (SELECT 1 FROM audit_events p
			                    WHERE p.sequence_number = e.sequence_number - 1
			                      AND p.payload_hash = e.previous_event_hash)),
			       (SELECT p.sequence_number FROM audit_events p
			         WHERE p.sequence_number = e.sequence_number - 1)
			FROM audit_events e
			WHERE e.event_id = $1`, eventID, PayloadHashSchemeJSONBTextV1).Scan(&scheme, &payloadOK, &linkOK, &predSeq)
	})
	if err != nil {
		return out, err
	}
	if scheme != nil {
		out.PayloadHashScheme = *scheme
	}
	out.PayloadHashMatches = payloadOK
	out.PreviousLinkMatches = linkOK
	out.PredecessorSequence = predSeq
	out.Status = classifyIntegrity(payloadOK, linkOK)
	return out, nil
}

// EventsSummary aggregates the tenant's events in [p.From, p.To].
func (s *PgStore) EventsSummary(ctx context.Context, p domain.EventsSummaryParams) (*domain.EventsSummary, error) {
	if p.TenantID == "" {
		return nil, domain.ErrTenantRequired
	}

	res := &domain.EventsSummary{
		From:            p.From,
		To:              p.To,
		LegalEntityID:   p.LegalEntityID,
		BySourceService: make([]domain.SourceCount, 0),
		ByEventType:     make([]domain.EventTypeCount, 0),
	}
	perDay := map[string]int64{}

	const scope = ` WHERE tenant_id = $1
	    AND ($2 = '' OR legal_entity_id = $2)
	    AND stored_at >= $3 AND stored_at <= $4`

	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", p.TenantID); err != nil {
			return fmt.Errorf("set tenant context: %w", err)
		}
		args := []any{p.TenantID, p.LegalEntityID, p.From, p.To}

		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*), MIN(stored_at), MAX(stored_at) FROM audit_events`+scope, args...,
		).Scan(&res.Total, &res.FirstStoredAt, &res.LastStoredAt); err != nil {
			return fmt.Errorf("count events: %w", err)
		}
		if res.Total == 0 {
			return nil
		}

		rows, err := tx.Query(ctx,
			`SELECT to_char(date_trunc('day', stored_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), COUNT(*)
			   FROM audit_events`+scope+` GROUP BY 1`, args...)
		if err != nil {
			return fmt.Errorf("events per day: %w", err)
		}
		for rows.Next() {
			var day string
			var n int64
			if err := rows.Scan(&day, &n); err != nil {
				rows.Close()
				return fmt.Errorf("scan day count: %w", err)
			}
			perDay[day] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		srcRows, err := tx.Query(ctx,
			`SELECT source_service, COUNT(*) AS n FROM audit_events`+scope+
				` GROUP BY source_service ORDER BY n DESC, source_service ASC LIMIT `+fmt.Sprint(summaryTopN), args...)
		if err != nil {
			return fmt.Errorf("events per source: %w", err)
		}
		for srcRows.Next() {
			var c domain.SourceCount
			if err := srcRows.Scan(&c.SourceService, &c.Count); err != nil {
				srcRows.Close()
				return fmt.Errorf("scan source count: %w", err)
			}
			res.BySourceService = append(res.BySourceService, c)
		}
		srcRows.Close()
		if err := srcRows.Err(); err != nil {
			return err
		}

		typeRows, err := tx.Query(ctx,
			`SELECT event_type, COUNT(*) AS n FROM audit_events`+scope+
				` GROUP BY event_type ORDER BY n DESC, event_type ASC LIMIT `+fmt.Sprint(summaryTopN), args...)
		if err != nil {
			return fmt.Errorf("events per type: %w", err)
		}
		for typeRows.Next() {
			var c domain.EventTypeCount
			if err := typeRows.Scan(&c.EventType, &c.Count); err != nil {
				typeRows.Close()
				return fmt.Errorf("scan type count: %w", err)
			}
			res.ByEventType = append(res.ByEventType, c)
		}
		typeRows.Close()
		return typeRows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("summarise audit events: %w", err)
	}
	res.ByDay = fillDays(p.From, p.To, perDay)

	if res.Total == 0 {
		return res, nil
	}

	integrity, err := s.summaryIntegrity(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("summarise audit event integrity: %w", err)
	}
	integrity.Truncated = res.Total > summaryIntegrityCap
	res.Integrity = integrity
	return res, nil
}

// summaryIntegrity re-checks the window's newest events (up to the cap) under
// platform scope — predecessors may belong to other tenants — and counts the
// verdicts. The explicit tenant_id predicate keeps platform scope from widening
// the set of events being counted.
func (s *PgStore) summaryIntegrity(ctx context.Context, p domain.EventsSummaryParams) (domain.IntegritySummary, error) {
	var out domain.IntegritySummary
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
			return fmt.Errorf("set platform scope: %w", err)
		}
		return tx.QueryRow(ctx, `
			WITH win AS (
			  SELECT e.sequence_number, e.payload, e.payload_hash, e.previous_event_hash, e.payload_hash_scheme
			    FROM audit_events e
			   WHERE e.tenant_id = $1
			     AND ($2 = '' OR e.legal_entity_id = $2)
			     AND e.stored_at >= $3 AND e.stored_at <= $4
			     AND e.sequence_number > 0
			   ORDER BY e.sequence_number DESC
			   LIMIT $5
			), chk AS (
			  SELECT CASE WHEN w.payload_hash_scheme = $6
			              THEN w.payload_hash = encode(sha256(convert_to(w.payload::text, 'UTF8')), 'hex')
			         END AS payload_ok,
			         ((w.sequence_number = 1 AND w.previous_event_hash IS NULL)
			          OR EXISTS (SELECT 1 FROM audit_events p
			                      WHERE p.sequence_number = w.sequence_number - 1
			                        AND p.payload_hash = w.previous_event_hash)) AS link_ok
			    FROM win w
			)
			SELECT COUNT(*),
			       COUNT(*) FILTER (WHERE payload_ok IS TRUE AND link_ok),
			       COUNT(*) FILTER (WHERE payload_ok IS NULL AND link_ok),
			       COUNT(*) FILTER (WHERE payload_ok IS FALSE OR NOT link_ok)
			  FROM chk`,
			p.TenantID, p.LegalEntityID, p.From, p.To, summaryIntegrityCap, PayloadHashSchemeJSONBTextV1,
		).Scan(&out.Checked, &out.Verified, &out.LinkedOnly, &out.Failed)
	})
	return out, err
}

// ── in-memory fake (unit tests) ───────────────────────────────────────────────

// SetStoredAtForTest backdates (or forward-dates) an event's stored_at, which
// the real database sets with DEFAULT NOW(). It lets tests exercise windows and
// per-day buckets.
func (f *FakeStore) SetStoredAtForTest(eventID string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storedAt == nil {
		f.storedAt = make(map[string]time.Time)
	}
	f.storedAt[eventID] = at.UTC()
}

// storedAtLocked is the event's stored_at; the caller holds f.mu.
func (f *FakeStore) storedAtLocked(eventID string) time.Time {
	if t, ok := f.storedAt[eventID]; ok {
		return t
	}
	return time.Now().UTC()
}

// integrityLocked mirrors PgStore.eventIntegrity for the in-memory chain: the
// fake hashes the raw payload, so every fake event counts as "re-derivable".
// The caller holds f.mu.
func (f *FakeStore) integrityLocked(eventID string) domain.EventIntegrity {
	e := f.events[eventID]
	out := domain.EventIntegrity{CheckedAt: time.Now().UTC(), PayloadHashScheme: PayloadHashSchemeJSONBTextV1}

	ok := hashPayload(e.Payload) == e.PayloadHash
	out.PayloadHashMatches = &ok

	idx := -1
	for i, id := range f.order {
		if id == eventID {
			idx = i
			break
		}
	}
	switch {
	case idx < 0:
		out.PreviousLinkMatches = false
	case idx == 0:
		out.PreviousLinkMatches = e.SequenceNumber == 1 && e.PreviousEventHash == ""
	default:
		prev := f.events[f.order[idx-1]]
		out.PreviousLinkMatches = e.SequenceNumber == prev.SequenceNumber+1 && e.PreviousEventHash == prev.PayloadHash
		if out.PreviousLinkMatches {
			seq := prev.SequenceNumber
			out.PredecessorSequence = &seq
		}
	}
	out.Status = classifyIntegrity(out.PayloadHashMatches, out.PreviousLinkMatches)
	return out
}

// GetEvent implements EventQueryStore on FakeStore.
func (f *FakeStore) GetEvent(_ context.Context, tenantID, eventID string) (*domain.EventDetail, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantRequired
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	e, ok := f.events[eventID]
	if !ok || e.TenantID != tenantID {
		return nil, domain.ErrEventNotFound
	}
	rec := domain.AuditEventRecord{
		EventID:        e.EventID,
		EventType:      e.EventType,
		TenantID:       e.TenantID,
		LegalEntityID:  e.LegalEntityID,
		PrincipalID:    e.PrincipalID,
		SourceService:  e.SourceService,
		SchemaVersion:  e.SchemaVersion,
		Payload:        e.Payload,
		StoredAt:       f.storedAtLocked(eventID),
		CorrelationID:  e.CorrelationID,
		CausationID:    e.CausationID,
		SequenceNumber: e.SequenceNumber,
		PayloadHash:    e.PayloadHash,
		PreviousHash:   e.PreviousEventHash,
	}
	fillDerivedFields(&rec)
	return &domain.EventDetail{AuditEventRecord: rec, Integrity: f.integrityLocked(eventID)}, nil
}

// EventsSummary implements EventQueryStore on FakeStore.
func (f *FakeStore) EventsSummary(_ context.Context, p domain.EventsSummaryParams) (*domain.EventsSummary, error) {
	if p.TenantID == "" {
		return nil, domain.ErrTenantRequired
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	res := &domain.EventsSummary{
		From:            p.From,
		To:              p.To,
		LegalEntityID:   p.LegalEntityID,
		BySourceService: make([]domain.SourceCount, 0),
		ByEventType:     make([]domain.EventTypeCount, 0),
	}
	perDay := map[string]int64{}
	perSource := map[string]int64{}
	perType := map[string]int64{}

	// Newest first, like the real query's ORDER BY sequence_number DESC, so the
	// integrity cap would keep the newest events.
	var inWindow []string
	for i := len(f.order) - 1; i >= 0; i-- {
		id := f.order[i]
		e := f.events[id]
		if e.TenantID != p.TenantID {
			continue
		}
		if p.LegalEntityID != "" && e.LegalEntityID != p.LegalEntityID {
			continue
		}
		at := f.storedAtLocked(id)
		if at.Before(p.From) || at.After(p.To) {
			continue
		}
		inWindow = append(inWindow, id)
		res.Total++
		if res.FirstStoredAt == nil || at.Before(*res.FirstStoredAt) {
			t := at
			res.FirstStoredAt = &t
		}
		if res.LastStoredAt == nil || at.After(*res.LastStoredAt) {
			t := at
			res.LastStoredAt = &t
		}
		perDay[at.Format("2006-01-02")]++
		perSource[e.SourceService]++
		perType[e.EventType]++
	}
	res.ByDay = fillDays(p.From, p.To, perDay)

	for name, n := range perSource {
		res.BySourceService = append(res.BySourceService, domain.SourceCount{SourceService: name, Count: n})
	}
	sort.Slice(res.BySourceService, func(i, j int) bool {
		a, b := res.BySourceService[i], res.BySourceService[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.SourceService < b.SourceService
	})
	if len(res.BySourceService) > summaryTopN {
		res.BySourceService = res.BySourceService[:summaryTopN]
	}
	for name, n := range perType {
		res.ByEventType = append(res.ByEventType, domain.EventTypeCount{EventType: name, Count: n})
	}
	sort.Slice(res.ByEventType, func(i, j int) bool {
		a, b := res.ByEventType[i], res.ByEventType[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.EventType < b.EventType
	})
	if len(res.ByEventType) > summaryTopN {
		res.ByEventType = res.ByEventType[:summaryTopN]
	}

	checked := inWindow
	if len(checked) > summaryIntegrityCap {
		checked = checked[:summaryIntegrityCap]
		res.Integrity.Truncated = true
	}
	for _, id := range checked {
		res.Integrity.Checked++
		switch f.integrityLocked(id).Status {
		case domain.IntegrityVerified:
			res.Integrity.Verified++
		case domain.IntegrityLinkedOnly:
			res.Integrity.LinkedOnly++
		default:
			res.Integrity.Failed++
		}
	}
	return res, nil
}
