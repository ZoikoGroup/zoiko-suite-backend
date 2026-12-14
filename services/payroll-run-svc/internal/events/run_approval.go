package events

import (
	"encoding/json"
	"time"

	"zoiko.io/payroll-run-svc/internal/domain"
)

// BuildRunApprovalEnvelope renders one signer receipt as a payroll.run.approval_recorded event,
// keyed by the run so the run's audit trail shows it. It carries the snapshot, the decision and
// the authorization decision behind it; not the reason text and no pay detail beyond the amount
// the signer's limit was checked against.
func BuildRunApprovalEnvelope(r domain.RunApprovalReceipt, a *domain.RunApprovals, tenantID string) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{
		"receipt_id": r.ReceiptID, "run_id": r.RunID, "legal_entity_id": r.LegalEntityID,
		"calculation_version": r.CalculationVersion, "calculation_hash": r.CalculationHash,
		"decision": r.Decision, "approver_id": r.ApproverID,
		"amount_basis": r.AmountBasis, "amount": r.Amount, "currency": r.Currency,
		"access_decision_id": r.AccessDecisionID, "decision_basis": r.DecisionBasis, "policy_set_version": r.PolicySetVersion,
		"approvals_collected": a.Collected, "approvals_required": a.Required, "complete": a.Complete, "rejected": a.Rejected,
		"decided_at": r.DecidedAt,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{
		EventType: domain.EventRunApprovalRecorded, EventVersion: "1.0", EmittedAt: time.Now().UTC(), SchemaVersion: "1.0",
		SourceService: "payroll-run-svc", CorrelationID: r.CorrelationID, TenantID: tenantID,
		LegalEntityID: r.LegalEntityID, ActorID: r.ApproverID, Payload: payload,
	})
}
