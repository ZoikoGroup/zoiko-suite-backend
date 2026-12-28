package domain

// rowVersioned is implemented by *Dispute, and so by every payload struct that embeds it.
type rowVersioned interface {
	aggregateRowVersion() (aggregateID string, rowVersion int64)
}

func (d *Dispute) aggregateRowVersion() (string, int64) {
	if d == nil {
		return "", 0
	}
	return d.ObligationID, d.RowVersion
}

// AggregateRowVersion is the row_version of the aggregate an event payload describes, after the write, provided that
// aggregate's id equals the event's entity id (directive A10). It is nil, never a guess, when the payload is not a
// versioned aggregate, names another aggregate, or carries no version. Obligation events and the obligation-due sweep
// payload read the obligation's row_version; dispute events read the dispute case's row_version (an open case is
// unique per obligation, and the event subject is the obligation id).
func AggregateRowVersion(payload any, entityID string) *int64 {
	var id string
	var n int64
	switch x := payload.(type) {
	case *Obligation:
		if x == nil {
			return nil
		}
		id, n = x.ObligationID, x.RowVersion
	case map[string]any:
		o, ok := x["obligation"].(*Obligation)
		if !ok || o == nil {
			return nil
		}
		id, n = o.ObligationID, o.RowVersion
	case rowVersioned:
		id, n = x.aggregateRowVersion()
	default:
		return nil
	}
	if id == "" || id != entityID || n < 1 {
		return nil
	}
	return &n
}
