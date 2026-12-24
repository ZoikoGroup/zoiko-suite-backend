package domain

// Tracker TR-05d4c (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B48): treasury posts a return's correction to
// general-ledger-svc and intercompany-accounting-svc under its own workload identity, naming the person who ran it as
// the accountable actor, instead of forwarding that person's principal.

// How an attempt reached general-ledger-svc and intercompany-accounting-svc: as treasury's own workload, or (interim,
// for a tenant still listed in TREASURY_WORKLOAD_FORWARD_TENANTS or with TREASURY_WORKLOAD_IDENTITY=off) by forwarding
// the person's principal. Carried on the attempt's event (correction_identity); general-ledger-svc and
// intercompany-accounting-svc record the workload on the correction itself.
const (
	CorrectionIdentityWorkload  = "WORKLOAD"
	CorrectionIdentityForwarded = "FORWARDED"
)

// Why a return is still CORRECTION_PENDING when treasury's workload identity could not be used. Neither falls back to
// forwarding the person's principal (Security Standard §1.2: no fail-open for material financial actions).
const (
	// PendingWorkloadIdentityRefused: identity-context refused treasury an envelope for the tenant (not enrolled, the
	// enrolment disabled, the client not registered for the audience, or not called over mTLS). An operator fixes the
	// enrolment or registration (identity-context RUNBOOK §13), then the correction is run again.
	PendingWorkloadIdentityRefused = "WORKLOAD_IDENTITY_REFUSED"
	// PendingWorkloadIdentityUnavailable: identity-context did not answer, or treasury's certificate is not issued yet.
	PendingWorkloadIdentityUnavailable = "WORKLOAD_IDENTITY_UNAVAILABLE"
)

var (
	// ErrWorkloadIdentityRefused: identity-context definitively refused treasury's workload envelope.
	ErrWorkloadIdentityRefused = errorString("identity-context refused treasury's workload identity for this tenant")
	// ErrWorkloadIdentityUnavailable: treasury's workload envelope could not be obtained now; retrying may succeed.
	ErrWorkloadIdentityUnavailable = errorString("treasury's workload identity is unavailable")
	// ErrLedgerSourceEventConflict: general-ledger-svc already holds a different request under the correction's source
	// event (treasury-return:<return_id>). Also wrapped with ErrLedgerRefused.
	ErrLedgerSourceEventConflict = errorString("general-ledger-svc holds a different request under the correction's source event")
)
