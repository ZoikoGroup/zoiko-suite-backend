package domain

import "fmt"

// VersionConflictError is returned when a caller sent an expected_version that is not the aggregate's current
// row_version. Nothing was changed. Current is the row_version the aggregate holds now.
type VersionConflictError struct {
	Expected int64
	Current  int64
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("version conflict: expected row_version %d, current is %d", e.Expected, e.Current)
}
