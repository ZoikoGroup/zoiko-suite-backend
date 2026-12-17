package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// maxVersionPeek bounds how much of a request body is read to look for expected_version. The body is put back
// for the handler whatever happens here.
const maxVersionPeek = 1 << 20

// expectVersion is the optimistic-concurrency contract for the state-changing routes of an aggregate. The caller MAY
// send expected_version (integer >= 1) in the JSON body or in the X-Expected-Version header. When it is absent the
// request is handled exactly as before. When it is malformed the answer is 400. When it is well formed it is
// carried in the request context and the store compares it with the row's row_version under the row lock, before it
// changes anything (409 version_conflict on a mismatch).
func expectVersion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var (
			have bool
			want int64
		)
		set := func(raw string) bool {
			v, err := parseExpectedVersion(raw)
			if err != nil {
				writeError(w, http.StatusBadRequest, "expected_version must be an integer of 1 or more")
				return false
			}
			if have && v != want {
				writeError(w, http.StatusBadRequest, "expected_version in the body and X-Expected-Version differ")
				return false
			}
			have, want = true, v
			return true
		}
		if h := r.Header.Get("X-Expected-Version"); strings.TrimSpace(h) != "" {
			if !set(h) {
				return
			}
		}
		if r.Body != nil && r.Body != http.NoBody {
			raw, err := io.ReadAll(io.LimitReader(r.Body, maxVersionPeek+1))
			_ = r.Body.Close()
			if err == nil && len(raw) > maxVersionPeek {
				writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			// A body that is not a JSON object is left for the handler to refuse as it always has.
			var peek struct {
				ExpectedVersion json.RawMessage `json:"expected_version"`
			}
			if json.Unmarshal(raw, &peek) == nil && len(peek.ExpectedVersion) > 0 && string(peek.ExpectedVersion) != "null" {
				if !set(string(peek.ExpectedVersion)) {
					return
				}
			}
		}
		if have {
			r = r.WithContext(store.WithExpectedVersion(r.Context(), want))
		}
		next.ServeHTTP(w, r)
	})
}

// parseExpectedVersion accepts a plain integer of 1 or more, as digits (a JSON number or a header value). A float,
// a string, a boolean, zero and a negative number are all refused.
func parseExpectedVersion(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 {
		return 0, errors.New("malformed expected_version")
	}
	return v, nil
}

// writeVersionConflict answers 409 version_conflict, with the row_version the caller should re-read against, when err
// is one. It reports whether it wrote the response.
func writeVersionConflict(w http.ResponseWriter, err error) bool {
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]interface{}{
		"error": domain.ErrVersionConflict.Error(), "code": "version_conflict",
		"row_version": vc.Current, "expected_version": vc.Expected,
	})
	return true
}

// checkExpected compares the caller's expected_version with an already-loaded aggregate, so a step with side effects
// before the store call (a legal-hold check, an evidence evaluation) is not run for a request that is going to be
// refused. The store repeats the comparison under the row lock, which is the one that counts.
func checkExpected(w http.ResponseWriter, r *http.Request, current int64) bool {
	if err := store.CheckExpectedVersion(r.Context(), current); err != nil {
		writeVersionConflict(w, err)
		return false
	}
	return true
}
