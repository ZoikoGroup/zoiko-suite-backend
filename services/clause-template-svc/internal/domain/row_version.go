package domain

import "fmt"

// VersionConflict means the caller's expected_version is not the aggregate's current row_version (HTTP 409
// version_conflict). Nothing was changed.
type VersionConflict struct {
	Expected int64
	Current  int64
}

func (e *VersionConflict) Error() string {
	return fmt.Sprintf("version conflict: expected row_version %d, current is %d", e.Expected, e.Current)
}
