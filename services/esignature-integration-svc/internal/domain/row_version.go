package domain

import (
	"errors"
	"fmt"
)

// ErrVersionConflict is returned (wrapped in a *VersionConflictError) when a caller's
// expected_version no longer matches the aggregate's row_version.
var ErrVersionConflict = errors.New("version_conflict")

// VersionConflictError carries the row_version the aggregate actually has, so the
// caller can re-read and retry.
type VersionConflictError struct {
	Expected int64
	Current  int64
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("version_conflict: expected row_version %d but the current row_version is %d", e.Expected, e.Current)
}

func (e *VersionConflictError) Is(target error) bool { return target == ErrVersionConflict }
