package projection

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/search-indexer-svc/internal/domain"
)

func legalEvent(t *testing.T, name string) (Event, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "legal_events", name))
	require.NoError(t, err)
	var e Event
	require.NoError(t, json.Unmarshal(raw, &e), "the runner decodes the message exactly like this")
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, "1.0", m["specversion"])
	return e, m
}

// testdata/legal_events holds exact envelopes as the eight legal services emit them: the legacy members with the
// ZS-EVENT-001 attributes beside them. The projection reads the legacy members; the canonical ones (type, subject,
// data, tenantid, ...) are unknown members and are ignored, never indexed.
func TestLegalEventsWithCanonicalAttributesDecodeFromTheirLegacyMembers(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "legal_events", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		name := filepath.Base(f)
		e, m := legalEvent(t, name)
		assert.Equal(t, m["event_id"], e.EventID, name)
		assert.Equal(t, m["id"], e.EventID, name)
		assert.Equal(t, m["event_type"], e.EventType, name+": the legacy event_type, not the canonical type, is what sources register")
		assert.Equal(t, "tenant-1", e.TenantID, name)
		assert.Equal(t, "le-1", e.LegalEntityID, name)
		assert.NotEmpty(t, e.SchemaVersion, name)
		assert.False(t, e.EmittedAt.IsZero(), name+": emitted_at is present (the legal services that carried only occurred_at now also carry emitted_at)")
		assert.JSONEq(t, string(mustMarshal(t, m["payload"])), string(e.Payload), name+": payload is the legacy member, not data")
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestProject_LegalEventsWithCanonicalAttributes(t *testing.T) {
	cases := []struct{ file, sourceType, eventType, idField, id string }{
		{"contract-lifecycle-contract.json", "contract", "contract.executed", "contract_id", "cccccccc-0000-4000-8000-000000000001"},
		{"obligations.json", "obligation", "obligation.created", "obligation_id", "bbbbbbbb-0000-4000-8000-000000000001"},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			src := testSource()
			src.SourceType, src.EventTypes, src.RestrictionEventTypes = c.sourceType, []string{c.eventType}, nil
			contract := testContract(domain.SearchFieldDefinition{FieldID: "doc_id", SourcePath: c.idField, Type: "KEYWORD",
				Filterable: true, Returnable: true, SensitivityClass: domain.SensitivityInternal})
			p, err := New(contract, src)
			require.NoError(t, err)

			e, _ := legalEvent(t, c.file)
			require.True(t, p.Handles(e.EventType))
			res, err := p.Project(e, "gen-1", "idx-1")
			require.NoError(t, err)
			assert.Equal(t, "tenant-1", res.Projection.TenantID)
			assert.Equal(t, c.id, res.Projection.SourceID)
			assert.Equal(t, c.id, res.Projection.Fields["doc_id"])
			assert.Equal(t, e.EventID, res.Record.LastEventID)
			assert.Len(t, res.Projection.Fields, 1, "only the registered field is indexed: data, subject, type and the rest are not")
		})
	}
}
