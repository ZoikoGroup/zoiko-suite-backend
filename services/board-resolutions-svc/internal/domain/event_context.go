package domain

import "time"

// AggregateRowVersion is the row_version of the aggregate a store write returned, after the write (nil for any other
// value). It is the aggregate version an event describes (directive A10): never a guess, and nil when the result is
// not one of the four versioned aggregates.
func AggregateRowVersion(v any) *int64 {
	var n int64
	switch x := v.(type) {
	case *BoardMeeting:
		n = x.RowVersion
	case *BoardResolution:
		n = x.RowVersion
	case *VotingPolicy:
		n = x.RowVersion
	case *IdentityBinding:
		n = x.RowVersion
	default:
		return nil
	}
	if n < 1 {
		return nil
	}
	return &n
}

// AggregateEffectiveAt is the domain effective date of the aggregate a store write returned: a resolution's
// effective_from. It is a calendar date, so it is returned as that date at 00:00 UTC; the time of day and the
// jurisdiction's zone are not known and not invented. nil when the value has no effective date or it does not parse.
func AggregateEffectiveAt(v any) *time.Time {
	r, ok := v.(*BoardResolution)
	if !ok || r.EffectiveFrom == "" {
		return nil
	}
	d, err := time.Parse("2006-01-02", r.EffectiveFrom)
	if err != nil {
		if d, err = time.Parse(time.RFC3339, r.EffectiveFrom); err != nil {
			return nil
		}
	}
	d = d.UTC()
	return &d
}
