package domain

// SettleOverlay derives EffectiveStatus from Status and the dispute overlay. It is DISPUTED while a case is open, and
// also while the legacy terminal DISPUTED status is still stored (rows that pre-date migration 000008 until a reviewer
// reconciles them); otherwise it is Status. Status itself is never touched: it stays the underlying fulfilment or
// breach state, so an open case cannot contradict it.
func (o *Obligation) SettleOverlay() {
	if o.DisputeOverlay != nil || o.Status == ObligationStatusDisputed {
		o.EffectiveStatus = string(ObligationStatusDisputed)
		return
	}
	o.EffectiveStatus = string(o.Status)
}

// BlockedBy returns the open case denying the command, as an error, or nil.
func (o *Obligation) BlockedBy(command string) error {
	if o.DisputeOverlay != nil && o.DisputeOverlay.DisputedScope.Blocks(command) {
		return DisputeBlocks{Command: command, Scope: o.DisputeOverlay.DisputedScope, CaseID: o.DisputeOverlay.CaseID}
	}
	return nil
}
