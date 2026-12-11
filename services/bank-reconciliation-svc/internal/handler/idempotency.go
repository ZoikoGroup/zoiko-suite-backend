package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/canonjson"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13: the durable Idempotency-Key contract (ZS-API-001 §5, §9, §9.1).
//
// The key identifies ONE command attempt and is the client's: it is not the X-Correlation-ID, which names a whole
// business flow and is shared by many commands. Scope: tenant + principal + route template + key. The request
// fingerprint covers the semantic request (method, route template, path ids, canonical body); it leaves out the
// correlation id, timestamps and If-Match (a concurrency token, not part of what is being asked).
//
// This middleware does the cheap part, before any other work: a key already completed with the same request is
// replayed with its original status and body; with a different request it is a 409. Otherwise it hands the claim to
// the store through the context, which records it in the command's own transaction (migration 000033), so concurrent
// first attempts, crashes and rollbacks are decided by the database, not here.

const maxIdempotencyBody = 1 << 20

var idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:~=+/@-]{1,255}$`)

func (h *Handler) idempotent(next http.HandlerFunc) http.HandlerFunc {
	return h.idempotentMode(next, false)
}

// idempotentBatch is idempotent for a command that does its work in many transactions (auto-match): the claim goes
// to the handler as a batch claim, not to the store, so each inner command claims its own derived key and the
// handler records the batch summary last (D7: "auto-match must claim the entire batch with a stored summary").
func (h *Handler) idempotentBatch(next http.HandlerFunc) http.HandlerFunc {
	return h.idempotentMode(next, true)
}

func (h *Handler) idempotentMode(next http.HandlerFunc, batch bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenantID, ok := h.requireTenant(w, r)
		if !ok {
			return
		}
		principalID, ok := h.requirePrincipal(w, r)
		if !ok {
			return
		}
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key == "" {
			writeError(w, http.StatusBadRequest, "idempotency_key_required", domain.ErrIdempotencyKeyRequired.Error())
			return
		}
		if !idempotencyKeyRe.MatchString(key) {
			writeError(w, http.StatusBadRequest, "invalid_idempotency_key",
				"the Idempotency-Key must be 1 to 255 characters of letters, digits and . _ : ~ = + / @ - (an opaque token, never built from business data)")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIdempotencyBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "could not read the request body")
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))

		route, params := routeOf(r)
		claim := domain.IdempotencyClaim{PrincipalID: principalID, RouteTemplate: route, Key: key,
			RequestHash: requestFingerprint(r.Method, route, params, body), Authz: &domain.AuthzRecorder{}}

		rec, err := h.store.LookupCommand(r.Context(), tenantID, claim)
		if err != nil {
			h.log.Error("idempotency lookup failed; refusing the command", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "could not establish replay protection for this command")
			return
		}
		if rec != nil {
			if rec.RequestHash != claim.RequestHash {
				writeError(w, http.StatusConflict, "idempotency_key_reuse_conflict", domain.ErrIdempotencyKeyConflict.Error())
				return
			}
			// CTO directive D7: a key answered from the archive. The command is never executed again; if the payload
			// was lawfully expired only the tombstone remains.
			if rec.Archived && rec.BodyExpired {
				writeError(w, http.StatusConflict, "idempotency_result_expired", domain.ErrIdempotencyResultExpired.Error())
				return
			}
			// CTO directive D7: authorization is rechecked on replay. A principal whose permission has been withdrawn
			// since the command ran no longer receives its stored result.
			for _, c := range rec.AuthzChecks {
				if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, c.Action); err != nil {
					h.writeAuthzErr(w, err)
					return
				}
			}
			if rec.Archived {
				w.Header().Set("Idempotency-Archived", "true")
			}
			writeReplay(w, rec.Status, rec.Body)
			return
		}
		r = r.WithContext(domain.WithAuthzRecorder(r.Context(), claim.Authz))
		if batch {
			next(w, r.WithContext(domain.WithBatchClaim(r.Context(), claim)))
			return
		}
		next(w, r.WithContext(domain.WithIdempotency(r.Context(), claim)))
	}
}

// routeOf returns the route template and the path parameters of the matched route.
func routeOf(r *http.Request) (string, map[string]string) {
	rc := chi.RouteContext(r.Context())
	if rc == nil {
		return r.URL.Path, nil
	}
	params := map[string]string{}
	for i, k := range rc.URLParams.Keys {
		if i < len(rc.URLParams.Values) {
			params[k] = rc.URLParams.Values[i]
		}
	}
	return rc.RoutePattern(), params
}

// requestFingerprint is the SHA-256 of the semantic request: the same amount written 5000 or 5000.0 is one request.
func requestFingerprint(method, route string, params map[string]string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(route))
	h.Write([]byte{0})
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k + "=" + params[k] + "\n"))
	}
	h.Write([]byte{0})
	h.Write(canonicalBody(body))
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalBody is the body in canonical JSON when it is JSON, else the raw bytes, so a malformed body still
// fingerprints (and is then refused by the handler's own validation).
func canonicalBody(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return append([]byte("raw:"), trimmed...)
	}
	out, err := canonjson.Marshal(v, canonjson.WithNormalizedNumbers())
	if err != nil {
		return append([]byte("raw:"), trimmed...)
	}
	return out
}

// writeReplay writes the original result of an earlier identical command.
func writeReplay(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotent-Replayed", "true")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	_, _ = w.Write([]byte("\n"))
}
