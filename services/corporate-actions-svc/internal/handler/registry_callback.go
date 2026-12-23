package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"zoiko.io/corporate-actions-svc/internal/domain"
)

// maxCallbackBody bounds a registry callback.
const maxCallbackBody = 1 << 20

// registryDigestHeader is the callback's signature: hex HMAC-SHA256 of the raw body under the configured secret,
// optionally written "sha256=<hex>".
const registrySignatureHeader = "X-Registry-Signature"

func pickTransportEvent(e *domain.TransportEvent) (string, string, interface{}) {
	return e.TransportEventID, e.LegalEntityID, e
}

// RegistryCallback records transport evidence from the registry about a submission: that it was delivered, received
// or failed, and what the registry says its status is. It is NOT an attestation:
//
//   - it needs a valid signature over the body (unsigned or wrongly signed callbacks are refused, and with no secret
//     configured every callback is refused);
//   - it must come from a workload identity that is on the REGISTRY_CALLBACK_WORKLOADS allow-list (403
//     CALLBACK_WORKLOAD_NOT_ALLOWED otherwise; an empty or unset list is 503 CALLBACK_WORKLOADS_NOT_CONFIGURED).
//     This is an authentication refusal, not containment: a listed workload's in-flight callback is still recorded
//     while the share-filing certification switch is engaged;
//   - it must come from a workload identity on the REGISTRY_CALLBACK_WORKLOADS allow-list (403
//     CALLBACK_WORKLOAD_NOT_ALLOWED otherwise; an empty or unset list is 503 CALLBACK_WORKLOADS_NOT_CONFIGURED).
//     That is an authentication refusal, not containment: a listed workload's in-flight callback is still recorded
//     while the share-filing certification switch is engaged;
//   - it must come from a workload identity: a request that carries a human principal is refused, so a person cannot
//     use the callback path to produce evidence that looks like it came from the registry;
//   - it never creates an acknowledgement, acceptance or rejection, and it does not satisfy the second-person review.
//     Only a human acknowledgement, independent of the submitter and reviewed by a second person, does;
//   - it must name a submission of this tenant, the same register change and (when both have one) the same registry
//     reference, otherwise it is refused as wrongly correlated;
//   - the same callback_id again records nothing (200, duplicate).
func (h *RegisterEvidenceHandler) RegistryCallback(w http.ResponseWriter, r *http.Request) {
	if len(h.callbackSecret) == 0 {
		writeErrorCode(w, http.StatusServiceUnavailable, codeCallbackNotConfigured, domain.ErrCallbackNotConfigured.Error())
		return
	}
	if len(h.callbackWorkloads) == 0 {
		writeErrorCode(w, http.StatusServiceUnavailable, codeCallbackWorkloadsNotConfigured, domain.ErrCallbackWorkloadsNotConfigured.Error())
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCallbackBody+1))
	if err != nil || len(raw) > maxCallbackBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if !validSignature(h.callbackSecret, raw, r.Header.Get(registrySignatureHeader)) {
		writeError(w, http.StatusUnauthorized, domain.ErrCallbackUnsigned.Error())
		return
	}
	workload := strings.TrimSpace(r.Header.Get("X-Workload-Id"))
	switch {
	case strings.TrimSpace(r.Header.Get("X-Principal-Id")) != "":
		writeError(w, http.StatusForbidden, "a registry callback is made by a workload identity, not by a person")
		return
	case workload == "":
		writeError(w, http.StatusUnauthorized, "X-Workload-Id is required: the callback must be made by the registry's workload identity")
		return
	}
	if !h.callbackWorkloads[workload] {
		// An authentication refusal, not containment: decided before and independently of the certification switch.
		writeErrorCode(w, http.StatusForbidden, codeCallbackWorkloadNotAllowed, domain.ErrCallbackWorkloadNotAllowed.Error())
		return
	}
	var cb domain.RegistryCallback
	if err := json.Unmarshal(raw, &cb); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := cb.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sum := sha256.Sum256(raw)
	corr := r.Header.Get("X-Correlation-ID")
	ctx := announceCorr(r.Context(), corr, workload, "share_filing.transport_received", pickTransportEvent)
	ev, dup, err := h.reg.RecordRegistryCallback(ctx, cb, workload, hex.EncodeToString(sum[:]), corr)
	if err != nil {
		if errors.Is(err, domain.ErrShareFilingNotFound) {
			// A callback naming a filing this tenant does not have is a wrong correlation, not a lookup.
			err = domain.ErrCallbackCorrelation
		}
		h.regErr(w, err, "failed to record the registry callback")
		return
	}
	status := http.StatusCreated
	if dup {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]interface{}{"transport_event": ev, "duplicate": dup, "evidence_kind": "TRANSPORT_ONLY",
		"acknowledgement_created": false})
}

func validSignature(secret, body []byte, header string) bool {
	header = strings.TrimPrefix(strings.TrimSpace(header), "sha256=")
	got, err := hex.DecodeString(header)
	if err != nil || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// Stable machine-readable codes carried in the "code" field of a refused callback.
const (
	codeCallbackNotConfigured          = "CALLBACK_NOT_CONFIGURED"
	codeCallbackWorkloadsNotConfigured = "CALLBACK_WORKLOADS_NOT_CONFIGURED"
	codeCallbackWorkloadNotAllowed     = "CALLBACK_WORKLOAD_NOT_ALLOWED"
)

func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
