package domain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

// Optional optimistic concurrency. board_meetings and board_resolutions carry a row_version that a database trigger
// increments on every update. A state-changing command may state the version it was based on (expected_version in the
// body, or the X-Expected-Version header); the store compares it with the current version under the row lock, before
// the change. A caller that states none gets exactly the behaviour it always had. Resolutions also have text_version
// (the resolution text counter); it is unrelated to row_version.

// requireExpectedVersion is the REQUIRE_EXPECTED_VERSION switch (Round 2 directive Q12). It is process-wide, set once at
// start-up, and OFF by default. When ON, a versioned command that states no expected version is refused with 428
// expected_version_required instead of being applied to whatever the aggregate has become. It is never silently
// bypassed: a malformed version is still 400 and a stale one is still 409 version_conflict either way.
var requireExpectedVersion atomic.Bool

var requireRegisterReferenced atomic.Bool

// SetRequireRegisterReferencedEntitlement turns on the L19 rule that opening voting needs a register-referenced snapshot.
func SetRequireRegisterReferencedEntitlement(on bool) { requireRegisterReferenced.Store(on) }

// RequireRegisterReferencedEntitlement reports whether an asserted entitlement snapshot is refused at open.
func RequireRegisterReferencedEntitlement() bool { return requireRegisterReferenced.Load() }

// SetRequireExpectedVersion turns the mandatory-precondition behaviour on or off.
func SetRequireExpectedVersion(on bool) { requireExpectedVersion.Store(on) }

// RequireExpectedVersion reports whether a stated version is mandatory.
func RequireExpectedVersion() bool { return requireExpectedVersion.Load() }

// ErrExpectedVersionInvalid is a stated expected version that is not an integer >= 1.
var ErrExpectedVersionInvalid = errors.New("expected_version must be an integer >= 1")

// VersionConflictError reports that the aggregate moved on since the caller read it.
type VersionConflictError struct {
	Expected int64
	Current  int64
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("version_conflict: expected row_version %d, current is %d", e.Expected, e.Current)
}

type expectedVersionKey struct{}

// WithExpectedVersion records the version the caller stated, for the store to check under the row lock.
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersionFrom returns the stated version, if any.
func ExpectedVersionFrom(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// CheckExpectedVersion returns a *VersionConflictError when the context carries an expected version that differs from
// current, and nil otherwise (including when none was stated).
func CheckExpectedVersion(ctx context.Context, current int64) error {
	if exp, ok := ExpectedVersionFrom(ctx); ok && exp != current {
		return &VersionConflictError{Expected: exp, Current: current}
	}
	return nil
}

// ResolveExpectedVersion merges the optional body value and the optional header value. It returns (0, false, nil) when
// neither is stated, and ErrExpectedVersionInvalid when a stated value is malformed, below 1, or the two disagree.
func ResolveExpectedVersion(body *int64, header string) (int64, bool, error) {
	var out int64
	have := false
	if body != nil {
		if *body < 1 {
			return 0, false, ErrExpectedVersionInvalid
		}
		out, have = *body, true
	}
	if h := strings.TrimSpace(header); h != "" {
		n, err := strconv.ParseInt(h, 10, 64)
		if err != nil || n < 1 {
			return 0, false, ErrExpectedVersionInvalid
		}
		if have && n != out {
			return 0, false, ErrExpectedVersionInvalid
		}
		out, have = n, true
	}
	return out, have, nil
}
