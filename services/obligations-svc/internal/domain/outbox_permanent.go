package domain

import "errors"

// PermanentPublishError is a publish failure that retrying cannot fix. The outbox relay parks such a row at once
// (status FAILED, the reason recorded as the prefix of last_error) instead of retrying it OutboxMaxAttempts times; the
// governed redrive (migration 000024) is what puts it back.
type PermanentPublishError struct {
	Reason string
	Err    error
}

func (e *PermanentPublishError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *PermanentPublishError) Unwrap() error { return e.Err }

// PermanentReason returns the reason of a PermanentPublishError in err's chain.
func PermanentReason(err error) (string, bool) {
	var p *PermanentPublishError
	if errors.As(err, &p) {
		return p.Reason, true
	}
	return "", false
}
