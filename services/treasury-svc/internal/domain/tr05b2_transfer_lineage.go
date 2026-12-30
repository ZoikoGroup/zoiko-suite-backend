package domain

// Tracker TR-05b2 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B50): a settled cross-entity transfer's journal
// and intercompany pair reach general-ledger-svc and intercompany-accounting-svc as treasury's own workload, as a
// return's correction does since TR-05d4c. Q12: "system-generated settlement records provider evidence and
// authorization lineage". No accountable person is named: the posting carries out what the transfer's people already
// authorized, and the lineage names them and the bank evidence it rests on (general-ledger-svc B36 records it with the
// posting execution).

import (
	"fmt"
	"strings"
)

// PostingLineage is general-ledger-svc's lineage (B36): who authorized what the posting carries out, and the evidence
// it rests on.
type PostingLineage struct {
	Authorizations []LineageAuthorization `json:"authorizations"`
	Evidence       []LineageEvidence      `json:"evidence"`
}

// LineageAuthorization is one person's part in the transfer.
type LineageAuthorization struct {
	Role        string `json:"role"`
	PrincipalID string `json:"principal_id"`
}

// LineageEvidence is one piece of evidence, by kind and reference.
type LineageEvidence struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// The roles and evidence kinds of a transfer's lineage.
const (
	LineageRoleMaker      = "MAKER"      // created the transfer
	LineageRoleChecker    = "CHECKER"    // approved it
	LineageRoleAuthorizer = "AUTHORIZER" // authorized it across entities
	LineageRoleExecutor   = "EXECUTOR"   // released its payment (B45)

	LineageEvidencePaymentAttempt = "PAYMENT_ATTEMPT" // payment-initiation-adapter-svc's attempt (BNK-06)
	LineageEvidenceSettledPayment = "SETTLED_PAYMENT" // the payment payment-status-svc reported settled (BNK-07)
	LineageEvidenceDebitLeg       = "DEBIT_LEG"       // the debit leg's statement evidence (TR-05c3)
	LineageEvidenceCreditLeg      = "CREDIT_LEG"      // the credit leg's confirmed inbound settlement (TR-05c3)
)

// maxLineageRef is general-ledger-svc's bound on a principal id or evidence reference (B36).
const maxLineageRef = 255

// ErrTransferLineageInvalid: the transfer's lineage cannot be sent as it is recorded (general-ledger-svc would refuse it,
// and nothing here is shortened or guessed).
var ErrTransferLineageInvalid = errorString("the transfer's authorization lineage or evidence cannot be recorded with its journal")

// TransferPostingLineage is a settled transfer's lineage: the people who made, approved, authorized and released it, and
// the payment attempt, the settled payment and each leg's live bank evidence. legs is nil when the leg evidence is not
// configured. A part the transfer does not have (a transfer released before B45 has no executor) is left out; a value
// general-ledger-svc would refuse (blank-padded, or longer than 255 characters) refuses the lineage instead.
func TransferPostingLineage(t *TreasuryTransfer, legs *TransferLegs) (*PostingLineage, error) {
	l := &PostingLineage{}
	for _, a := range [][2]string{
		{LineageRoleMaker, t.MakerPrincipalID}, {LineageRoleChecker, t.CheckerPrincipalID},
		{LineageRoleAuthorizer, t.AuthorizerPrincipalID}, {LineageRoleExecutor, t.SubmittedByPrincipalID},
	} {
		if a[1] == "" {
			continue
		}
		if !lineageRef(a[1]) {
			return nil, fmt.Errorf("%w: the %s's principal id", ErrTransferLineageInvalid, strings.ToLower(a[0]))
		}
		l.Authorizations = append(l.Authorizations, LineageAuthorization{Role: a[0], PrincipalID: a[1]})
	}
	evidence := [][2]string{{LineageEvidencePaymentAttempt, t.PaymentAttemptID}, {LineageEvidenceSettledPayment, t.SettlementPaymentID}}
	if legs != nil {
		if legs.Debit != nil {
			evidence = append(evidence, [2]string{LineageEvidenceDebitLeg, legs.Debit.EvidenceReference})
		}
		if legs.Credit != nil {
			evidence = append(evidence, [2]string{LineageEvidenceCreditLeg, legs.Credit.EvidenceReference})
		}
	}
	for _, e := range evidence {
		if e[1] == "" {
			continue
		}
		if !lineageRef(e[1]) {
			return nil, fmt.Errorf("%w: the %s reference", ErrTransferLineageInvalid, e[0])
		}
		l.Evidence = append(l.Evidence, LineageEvidence{Kind: e[0], Ref: e[1]})
	}
	switch {
	case len(l.Authorizations) == 0:
		return nil, fmt.Errorf("%w: nobody is recorded as having authorized the transfer", ErrTransferLineageInvalid)
	case len(l.Evidence) == 0:
		return nil, fmt.Errorf("%w: the transfer carries no payment or bank evidence", ErrTransferLineageInvalid)
	}
	return l, nil
}

func lineageRef(s string) bool {
	return s == strings.TrimSpace(s) && len(s) <= maxLineageRef
}

// Why general-ledger-svc or intercompany-accounting-svc definitively refused a transfer's journal or pair sent as
// treasury's workload (a 4xx other than a timeout or rate limit; after one retry for a refused envelope). A retry does
// not help: the workload's grant, the transfer's journal or its lineage needs someone's attention.
var (
	ErrTransferLedgerRefused       = errorString("general-ledger-svc refused the transfer's journal")
	ErrTransferIntercompanyRefused = errorString("intercompany-accounting-svc refused the transfer's intercompany pair")
)
