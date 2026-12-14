package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/purchase-order-svc/internal/contractref"
	"zoiko.io/purchase-order-svc/internal/domain"
)

// maxContractIDLen bounds a contract id; contract-lifecycle-svc issues
// "ctr-<uuid>", well inside it.
const maxContractIDLen = 128

// WithContracts enables verification of a contract_id against
// contract-lifecycle-svc. Without it, an order that names a contract is refused:
// an unverifiable link is never recorded.
func (h *Handler) WithContracts(c contractref.Client) *Handler { h.contracts = c; return h }

// normaliseContractID trims the id; an empty value means "no contract".
func normaliseContractID(p *string) (*string, error) {
	if p == nil {
		return nil, nil
	}
	id := strings.TrimSpace(*p)
	if id == "" {
		return nil, nil
	}
	if len(id) > maxContractIDLen {
		return nil, errors.New("contract_id is too long")
	}
	for _, r := range id {
		if r < 0x21 || r == 0x7f || r == ',' {
			return nil, errors.New("contract_id contains a character that is not allowed")
		}
	}
	return &id, nil
}

// verifyContract checks the contract an order names. A nil id is not an error.
func (h *Handler) verifyContract(ctx context.Context, tenantID, principalID, legalEntityID string, id *string) error {
	if id == nil {
		return nil
	}
	if h.contracts == nil {
		return domain.ErrContractServiceUnavailable
	}
	_, err := h.contracts.GetInForce(ctx, tenantID, principalID, legalEntityID, *id)
	return err
}

func (h *Handler) writeContractErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrContractNotFound):
		writeError(w, http.StatusUnprocessableEntity, "contract_not_found", err.Error())
	case errors.Is(err, domain.ErrContractMismatch):
		writeError(w, http.StatusUnprocessableEntity, "contract_mismatch", err.Error())
	case errors.Is(err, domain.ErrContractNotInForce):
		writeError(w, http.StatusUnprocessableEntity, "contract_not_in_force", err.Error())
	default:
		h.log.Error("contract-lifecycle-svc verification failed — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "contract_service_unavailable", "")
	}
}

// parseContractIDs reads a comma-separated contract_ids query value.
func parseContractIDs(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var ids []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		id, err := normaliseContractID(&p)
		if err != nil || id == nil {
			return nil, errors.New("contract_ids must be comma-separated contract ids")
		}
		ids = append(ids, *id)
	}
	if len(ids) > maxRequestIDFilter {
		return nil, errors.New("contract_ids accepts at most 200 ids")
	}
	return ids, nil
}

// ContractRollup serves GET /v1/purchase-orders/contract-rollup?contract_ids=:
// for each contract named, how many orders are pending or issued under it and
// how far receipt and invoicing have got. A contract with no order is returned
// with status NO_ORDERS rather than omitted, so absence is never ambiguous.
func (h *Handler) ContractRollup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	ids, err := parseContractIDs(r.URL.Query().Get("contract_ids"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
		return
	}
	if len(ids) == 0 {
		writeError(w, http.StatusBadRequest, "missing_field", "contract_ids")
		return
	}
	principalID, ok := h.readCaller(w, r)
	if !ok {
		return
	}
	if !h.checkRead(w, r, principalID, tenantID) {
		return
	}
	found, err := h.store.ContractRollups(r.Context(), tenantID, ids)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			writeError(w, http.StatusBadRequest, "invalid_field", "tenant scope must be a UUID")
			return
		}
		h.log.Error("ContractRollup: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	out := make(map[string]domain.ContractRollup, len(ids))
	for _, id := range ids {
		if ro, ok := found[id]; ok {
			out[id] = ro
			continue
		}
		ro := domain.ContractRollup{ContractID: id}
		ro.Derive()
		out[id] = ro
	}
	writeJSON(w, http.StatusOK, map[string]any{"contracts": out})
}
