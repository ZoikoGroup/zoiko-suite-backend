package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/store"
)

// ExpectedVersionHeader is the optional header form of expected_version.
const ExpectedVersionHeader = "X-Expected-Version"

const maxExpectedVersionBody = 1 << 20

// parseExpectedVersion accepts only a positive base-10 integer.
func parseExpectedVersion(s string) (int64, bool) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v < 1 {
		return 0, false
	}
	return v, true
}

// ExpectedVersion is the optional-optimistic-concurrency middleware for state-changing
// routes on the envelope and participant aggregates. It reads expected_version from the
// JSON body or the X-Expected-Version header and puts it on the request context; the
// store compares it with row_version under the row lock. Absent means no check and the
// request is untouched. Present but not an integer >= 1 is a 400, and so is a header and
// a body that disagree.
func ExpectedVersion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var (
			have bool
			want int64
		)
		if h := r.Header.Get(ExpectedVersionHeader); strings.TrimSpace(h) != "" {
			v, ok := parseExpectedVersion(h)
			if !ok {
				writeInvalidExpectedVersion(w)
				return
			}
			have, want = true, v
		}
		if r.Body != nil && r.Body != http.NoBody {
			raw, err := io.ReadAll(io.LimitReader(r.Body, maxExpectedVersionBody))
			_ = r.Body.Close()
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var probe map[string]json.RawMessage
			// A body that is not a JSON object is the handler's to reject.
			if json.Unmarshal(raw, &probe) == nil {
				if rv, present := probe["expected_version"]; present && string(bytes.TrimSpace(rv)) != "null" {
					v, ok := parseExpectedVersion(string(rv))
					if !ok {
						writeInvalidExpectedVersion(w)
						return
					}
					if have && v != want {
						writeInvalidExpectedVersion(w)
						return
					}
					have, want = true, v
				}
			}
		}
		if have {
			r = r.WithContext(store.WithExpectedVersion(r.Context(), want))
		}
		next.ServeHTTP(w, r)
	})
}

func writeInvalidExpectedVersion(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"error":   "invalid_expected_version",
		"message": "expected_version must be an integer >= 1, and the X-Expected-Version header and body field must agree",
	})
}

// writeVersionConflict answers 409 version_conflict with the current row_version.
// It returns false when err is not a version conflict.
func writeVersionConflict(w http.ResponseWriter, err error) bool {
	var vc *domain.VersionConflictError
	if !errors.As(err, &vc) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]interface{}{
		"error":            "version_conflict",
		"message":          vc.Error(),
		"row_version":      vc.Current,
		"expected_version": vc.Expected,
	})
	return true
}
