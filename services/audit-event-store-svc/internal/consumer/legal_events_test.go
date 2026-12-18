package consumer_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/audit-event-store-svc/internal/store"
)

// testdata/legal_events holds exact envelopes as the eight legal services emit them: the legacy members with the
// ZS-EVENT-001 attributes (specversion, id, type, subject, tenantid, data, ...) beside them. This consumer reads the
// legacy members only; the extra members must neither reject the event nor change what is stored.
func TestLegalEventsWithCanonicalAttributesAreStoredFromTheirLegacyMembers(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "legal_events", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			require.NoError(t, err)
			var m map[string]any
			require.NoError(t, json.Unmarshal(raw, &m))
			require.Equal(t, "1.0", m["specversion"])
			require.Equal(t, m["event_id"], m["id"], "canonical id must be the legacy event_id")

			s := store.NewFakeStore()
			c := newConsumer(t, s)
			eventID := m["event_id"].(string)
			require.NoError(t, c.Handle(context.Background(), eventID, raw))
			require.NoError(t, c.Handle(context.Background(), eventID, raw), "a redelivery is a no-op")
			assert.Equal(t, 1, s.Count())

			got, ok := s.Get(eventID)
			require.True(t, ok)
			assert.Equal(t, m["event_type"], got.EventType, "the legacy event_type, not the canonical type, is the stored type")
			assert.Equal(t, m["source_service"], got.SourceService)
			assert.Equal(t, m["schema_version"], got.SchemaVersion)
			assert.Equal(t, "tenant-1", got.TenantID)
			assert.Equal(t, "le-1", got.LegalEntityID)
			assert.Equal(t, "actor-1", got.PrincipalID)
			assert.Equal(t, "corr-1", got.CorrelationID)
			assert.JSONEq(t, mustJSON(t, m["payload"]), string(got.Payload), "the legacy payload member is what is stored")
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
