package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/store"
)

// Optional optimistic concurrency. A state-changing command may carry expected_version (integer >= 1) in its JSON
// body or in the X-Expected-Version header. Absent: the command behaves exactly as it always has. Present and
// malformed: 400. Present and not the aggregate's current row_version: 409 version_conflict, decided by the store
// under the row lock before anything changes.

const expectedVersionHeader = "X-Expected-Version"

const maxExpectedVersionBody = 1 << 20

func parseExpected(raw string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 1 {
		return 0, errors.New("expected_version must be an integer >= 1")
	}
	return v, nil
}

// expectedVersion is middleware for the state-changing routes of the versioned aggregates. It leaves the body
// readable for the handler.
func expectedVersion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var have bool
		var want int64
		if h := r.Header.Get(expectedVersionHeader); h != "" {
			v, err := parseExpected(h)
			if err != nil {
				writeCoded(w, http.StatusBadRequest, "invalid_expected_version", err.Error())
				return
			}
			want, have = v, true
		}
		if r.Body != nil && r.ContentLength != 0 {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxExpectedVersionBody))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
			// A body that is not a JSON object is the handler's to reject; only the field is read here.
			var probe struct {
				V json.RawMessage `json:"expected_version"`
			}
			if json.Unmarshal(body, &probe) == nil && len(probe.V) > 0 && string(probe.V) != "null" {
				v, err := parseExpected(string(probe.V))
				if err != nil {
					writeCoded(w, http.StatusBadRequest, "invalid_expected_version", err.Error())
					return
				}
				if have && v != want {
					writeCoded(w, http.StatusBadRequest, "invalid_expected_version",
						"expected_version in the body and the "+expectedVersionHeader+" header disagree")
					return
				}
				want, have = v, true
			}
		}
		if have {
			r = r.WithContext(store.WithExpectedVersion(r.Context(), want))
		}
		next.ServeHTTP(w, r)
	})
}

// writeVersionConflict answers 409 version_conflict with the current row_version so the caller can re-read and retry.
func writeVersionConflict(w http.ResponseWriter, vc *domain.VersionConflict) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": vc.Error(), "code": "version_conflict",
		"row_version": vc.Current, "expected_version": vc.Expected})
}
