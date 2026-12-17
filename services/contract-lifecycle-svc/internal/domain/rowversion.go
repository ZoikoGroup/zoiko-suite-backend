package domain

import "fmt"

// VersionConflict is returned when a caller stated expected_version and the
// aggregate's row_version has moved on. Current is the row_version found under
// the row lock; nothing was changed.
type VersionConflict struct {
	Current int64
}

func (e *VersionConflict) Error() string {
	return fmt.Sprintf("row_version is %d, which differs from expected_version", e.Current)
}
