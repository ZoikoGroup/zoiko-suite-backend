package kafka

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With no X-Event-ID header the dedup id comes from the body. A legal event carries both event_id and the canonical
// id (the same value); event_id wins and the two agree, so either name de-duplicates to one row.
func TestExtractEventIDOnLegalEventsWithCanonicalAttributes(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "legal_events", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		got := extractEventID(kafka.Message{Topic: "zoiko.contract.events", Partition: 1, Offset: 7, Value: raw})
		assert.Equal(t, m["event_id"], got, filepath.Base(f))
		assert.Equal(t, m["id"], got, filepath.Base(f))
	}
}
