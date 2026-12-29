package handler

import (
	"context"

	"zoiko.io/bank-reconciliation-svc/internal/authz"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// CTO directive D7: a keyed command's stored result is only replayed to a principal who still holds the permissions
// the command needed. The authorization client is wrapped so every check the command PASSES is recorded in the
// request's recorder (when a keyed command is running), and stored with the claim.

type recordingAuthz struct{ inner AuthZClient }

func (a recordingAuthz) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	err := a.inner.CheckAllowed(ctx, principalID, legalEntityID, actionType)
	if err == nil {
		recordCheck(ctx, legalEntityID, actionType)
	}
	return err
}

// recordingDecider keeps the inner client's ability to return the full decision (authz.Decider).
type recordingDecider struct {
	recordingAuthz
	decider authz.Decider
}

func (a recordingDecider) Decide(ctx context.Context, principalID, legalEntityID, actionType string) (domain.AuthorityDecision, error) {
	d, err := a.decider.Decide(ctx, principalID, legalEntityID, actionType)
	if err == nil {
		recordCheck(ctx, legalEntityID, actionType)
	}
	return d, err
}

func recordCheck(ctx context.Context, legalEntityID, action string) {
	if r := domain.AuthzRecorderFrom(ctx); r != nil {
		r.Record(domain.AuthzCheck{LegalEntityID: legalEntityID, Action: action})
	}
}

func recordAuthz(inner AuthZClient) AuthZClient {
	if inner == nil {
		return nil
	}
	base := recordingAuthz{inner: inner}
	if d, ok := inner.(authz.Decider); ok {
		return recordingDecider{recordingAuthz: base, decider: d}
	}
	return base
}
