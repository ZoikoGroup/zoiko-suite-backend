package idenv

// Who a read is for, decided from what the gate verified.
//
// A service that guards its reads (doc 05 §3.1: every request is authorized)
// must not ask authorization-svc about every caller the same way. A person
// reading a register is asked about: does this principal hold the read
// action? A service reading on its own account is not a person and holds no
// person's grants; which services may connect at all is already decided by the
// gate's peer allow-list (IDENTITY_PEERS / MTLS_ALLOWED_CLIENTS).
//
// The headers alone cannot tell the two apart. The envelope resolver copied
// into most services forwards the USER's X-Principal-Id on its registry reads,
// with no workload id, so "a principal is present" does not mean "a person is
// asking". X-Identity-Basis does: the gate deletes any inbound copy and stamps
// it from what it verified (gate.go, stamp).

// ReaderKind says how a read must be authorized.
type ReaderKind int

const (
	// ReaderNone: nobody is identified. The caller answers 401.
	ReaderNone ReaderKind = iota
	// ReaderService: a service reading on its own account. Admitted.
	ReaderService
	// ReaderPerson: a person. Ask authorization-svc about X-Principal-Id.
	ReaderPerson
)

// ClassifyReader decides who a read is for from the stamped X-Identity-Basis,
// X-Principal-Id and X-Workload-Id.
//
//   - verified_envelope: a person calling directly (the console sends its
//     envelope). Checked as that person.
//   - mtls_peer: a verified service on the allow-list. Admitted even when it
//     carries a principal: that is the person it acts for, not the reader.
//   - asserted, or no basis (gate in warn or off mode, local only): nothing was
//     verified, so the headers decide. A principal is checked as a person;
//     a workload with no principal is admitted as a service.
func ClassifyReader(basis, principalID, workloadID string) ReaderKind {
	switch Basis(basis) {
	case BasisPeer:
		return ReaderService
	case BasisEnvelope:
		if principalID == "" {
			return ReaderNone
		}
		return ReaderPerson
	}
	if principalID != "" {
		return ReaderPerson
	}
	if workloadID != "" {
		return ReaderService
	}
	return ReaderNone
}
