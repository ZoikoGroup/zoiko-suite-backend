package domain

// Idempotency-Key errors for ACC-01's replay-protected commands.
//
// Kept in their own file rather than appended to types.go's error block so a
// concurrent change to the account types does not collide with this one; the
// sentinel is still a plain package-level errorString like every other domain
// error.

// ErrIdempotencyKeyConflict is returned when an Idempotency-Key was already
// claimed by a different command, or by the same command on a different
// account. The same key must replay the same command, never execute a new one.
var ErrIdempotencyKeyConflict = errorString("idempotency key already used for a different command or account")

// AnswersCreate reports whether journal j, found under a create request's correlation_id, is that request's own journal, so the
// request is answered with it rather than refused (tracker ID-15).
//
// A journal that recorded its request hash answers only the request with the same hash. One without a hash predates migration
// 000042 or was written by another path. A plain create from before the migration is still replayed, as it always was: its
// fingerprint was never kept, so it cannot be compared. Anything a create does not produce is never this request's journal:
// a reversal, a correction, a recurring instance, an event or kernel posting.
func (j *JournalHeader) AnswersCreate(requestHash string) bool {
	if j.RequestHash != nil {
		return *j.RequestHash == requestHash
	}
	return j.ReversalOfJournalID == nil && j.CorrectionOfJournalID == nil && j.RecurringTemplateID == nil &&
		j.PostingExecutionID == nil && j.SourceAccountingEventID == nil && j.SourceEventID == nil
}
