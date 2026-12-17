package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

const (
	headerExpectedVersion = "X-Expected-Version"
	codeVersionConflict   = "version_conflict"
	codeInvalidVersion    = "invalid_expected_version"
)

// withExpectedVersion wraps a state-changing handler so it accepts an OPTIONAL expected_version (integer >= 1) in
// the JSON body or the X-Expected-Version header. Absent: the request goes on unchanged. Present: it travels to the
// store on the request context, which compares it with the aggregate's row_version under the row lock. A value
// that is not an integer >= 1, or a body and header that disagree, is refused 400 before anything else happens.
func withExpectedVersion(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var raw string
		if h := strings.TrimSpace(r.Header.Get(headerExpectedVersion)); h != "" {
			raw = h
		}
		if r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			var probe map[string]json.RawMessage
			if json.Unmarshal(body, &probe) == nil {
				if v, ok := probe["expected_version"]; ok {
					bv := strings.TrimSpace(string(v))
					if raw != "" && raw != bv {
						writeCoded(w, http.StatusBadRequest, codeInvalidVersion, "expected_version in the body and X-Expected-Version differ")
						return
					}
					raw = bv
				}
			}
		}
		if raw == "" {
			next(w, r)
			return
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			writeCoded(w, http.StatusBadRequest, codeInvalidVersion, "expected_version must be an integer of 1 or more")
			return
		}
		next(w, r.WithContext(store.WithExpectedVersion(r.Context(), n)))
	}
}

// writeVersionConflict answers 409 version_conflict with the aggregate's current row_version, if err is one.
func writeVersionConflict(w http.ResponseWriter, err error) bool {
	var vc *domain.VersionConflictError
	if !errors.As(err, &vc) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]interface{}{"error": vc.Error(), "code": codeVersionConflict, "row_version": vc.Current})
	return true
}
