package handler

import (
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/tenant-entity-registry-svc/internal/domain"
)

// A list with nothing in it is an empty array, never null: the console reads
// `items` as an array, and a nil slice encoded as null made it report "could
// not be read" for every entity with no parent/subsidiary link or extra
// jurisdiction (3 Dec 2026).
func TestWritePaginatedEmptyListIsAnArray(t *testing.T) {
	w := httptest.NewRecorder()
	var none []*domain.EntityHierarchy
	writePaginated(w, none, "")
	if got := strings.TrimSpace(w.Body.String()); !strings.Contains(got, `"items":[]`) {
		t.Fatalf("body = %s, want items to be []", got)
	}
	w = httptest.NewRecorder()
	writePaginated(w, []*domain.EntityHierarchy{{HierarchyID: "h-1"}}, "next")
	if got := w.Body.String(); !strings.Contains(got, `"h-1"`) || !strings.Contains(got, `"next_cursor":"next"`) {
		t.Fatalf("body = %s, want the item and the cursor", got)
	}
}
