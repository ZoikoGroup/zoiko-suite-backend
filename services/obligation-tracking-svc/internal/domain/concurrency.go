package domain

import "fmt"

// ErrInvalidExpectedVersion means expected_version / X-Expected-Version was present but not an integer >= 1.
type ErrInvalidExpectedVersion struct{ Detail string }

func (e ErrInvalidExpectedVersion) Error() string { return e.Detail }

// VersionConflict means the caller's expected row_version is not the obligation's current one. Current is the
// row_version the caller should re-read against.
type VersionConflict struct{ Current int64 }

func (e VersionConflict) Error() string {
	return fmt.Sprintf("obligation was changed by someone else: current row_version is %d", e.Current)
}
