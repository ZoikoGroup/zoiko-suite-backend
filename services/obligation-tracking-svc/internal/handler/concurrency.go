package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// HeaderExpectedVersion is the optional optimistic-concurrency header; the JSON body field expected_version is the
// equivalent. Both name the row_version the caller last read.
const HeaderExpectedVersion = "X-Expected-Version"

// parseExpectedVersion returns the caller's expected row_version, or (0, false, nil) when none was sent. A value that
// is present but not an integer >= 1 (or a body and header that disagree) is an ErrInvalidExpectedVersion.
func parseExpectedVersion(r *http.Request, body []byte) (int64, bool, error) {
	parse := func(s string) (int64, error) {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || n < 1 {
			return 0, domain.ErrInvalidExpectedVersion{Detail: "expected_version must be an integer >= 1"}
		}
		return n, nil
	}
	var fromBody, fromHeader *int64
	var probe struct {
		ExpectedVersion json.RawMessage `json:"expected_version"`
	}
	if len(body) > 0 && json.NewDecoder(bytes.NewReader(body)).Decode(&probe) == nil {
		if raw := strings.TrimSpace(string(probe.ExpectedVersion)); raw != "" && raw != "null" {
			n, err := parse(raw)
			if err != nil {
				return 0, false, err
			}
			fromBody = &n
		}
	}
	if h := r.Header.Get(HeaderExpectedVersion); strings.TrimSpace(h) != "" {
		n, err := parse(h)
		if err != nil {
			return 0, false, err
		}
		fromHeader = &n
	}
	switch {
	case fromBody != nil && fromHeader != nil && *fromBody != *fromHeader:
		return 0, false, domain.ErrInvalidExpectedVersion{Detail: "expected_version and X-Expected-Version disagree"}
	case fromBody != nil:
		return *fromBody, true, nil
	case fromHeader != nil:
		return *fromHeader, true, nil
	}
	return 0, false, nil
}

// bindWrite prepares a state-changing command on an existing obligation. When req is non-nil the JSON body is decoded
// into it (400 on failure, as before). The optional expected_version / X-Expected-Version is parsed (400
// invalid_expected_version when malformed) and attached to the returned request's context, where the store checks it
// under the row lock. With none sent the request is returned unchanged.
func (h *Handler) bindWrite(w http.ResponseWriter, r *http.Request, req any) (*http.Request, bool) {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return r, false
		}
	}
	if req != nil {
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return r, false
		}
	}
	v, present, err := parseExpectedVersion(r, body)
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_expected_version", err.Error())
		return r, false
	}
	if present {
		r = r.WithContext(store.WithExpectedVersion(r.Context(), v))
	}
	return r, true
}

// writeVersionConflict answers 409 version_conflict with the obligation's current row_version.
func writeVersionConflict(w http.ResponseWriter, c domain.VersionConflict) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": c.Error(), "code": "version_conflict", "row_version": c.Current})
}
