package domain

import "fmt"

// TR-18 (treasury A8): ZS-SVC-E-001 §4 "Mutable aggregates use
// expected-version/ETag semantics." A bank account carries a row version
// (BankAccount.RowVersion). Every account command names the version it was
// decided on; if the account has changed since, the command is refused and
// nothing is written.
//
// AccountCommandVersion: in the command params, ExpectedVersion 0 means an
// unconditional internal call; any other value must equal the account's
// current version, checked in the same UPDATE that applies the command. The
// HTTP API never passes 0: it refuses a command that names no version (428).

// ErrStaleAccountVersion: the account has changed since the version the
// caller sent.
var ErrStaleAccountVersion = errorString("bank account has changed since the supplied version")

// StaleAccountVersionError is ErrStaleAccountVersion with the account's
// current version, which the API returns as the ETag so the caller can
// reload.
type StaleAccountVersionError struct {
	Current int64
}

func (e *StaleAccountVersionError) Error() string {
	return fmt.Sprintf("%s (current version %d)", ErrStaleAccountVersion, e.Current)
}

// Is makes errors.Is(err, ErrStaleAccountVersion) true.
func (e *StaleAccountVersionError) Is(target error) bool { return target == ErrStaleAccountVersion }
