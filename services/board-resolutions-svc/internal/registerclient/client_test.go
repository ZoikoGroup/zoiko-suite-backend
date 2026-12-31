package registerclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

const boardBody = `{"legal_entity_id":"le-1","as_of":"2026-06-30","directors":[
 {"appointment_id":"a-1","person_id":"p-1"},{"appointment_id":"a-2","person_id":"p-2"}],"count":2}`

const capBody = `{"legal_entity_id":"le-1","as_of":"2026-06-30","classes":[
 {"share_class_id":"sc-v","voting_rights":true,"holders":[{"holder_id":"h-1","quantity":60},{"holder_id":"h-0","quantity":0}]},
 {"share_class_id":"sc-n","voting_rights":false,"holders":[{"holder_id":"h-9","quantity":5}]}]}`

func fake(t *testing.T, board, cap string, status int) (*httptest.Server, *[]http.Header) {
	t.Helper()
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		if r.URL.Query().Get("legal_entity_id") != "le-1" || r.URL.Query().Get("as_of") != "2026-06-30" {
			t.Errorf("bad query: %s", r.URL.RawQuery)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("ETag", `"v7"`)
		switch r.URL.Path {
		case "/v1/board":
			_, _ = w.Write([]byte(board))
		case "/v1/cap-table":
			_, _ = w.Write([]byte(cap))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func fetch(c *Client, include ...string) (*Result, error) {
	return c.FetchRoster(context.Background(), "t-1", "pr-1", "le-1", "corr-1", "2026-06-30", include)
}

func TestFetchRoster_DirectorsAndVotingHolders(t *testing.T) {
	srv, seen := fake(t, boardBody, capBody, http.StatusOK)
	res, err := fetch(NewClient(srv.URL), domain.RosterIncludeDirectors, domain.RosterIncludeVotingHolders)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 3 {
		t.Fatalf("want 2 directors + 1 voting holder (zero-quantity and non-voting skipped), got %+v", res.Entries)
	}
	last := res.Entries[2]
	if last.VoterID != "h-1" || last.Capacity != domain.CapacityShareholder || last.Quantity == nil || *last.Quantity != 60 || last.SourceRef != "sc-v" {
		t.Fatalf("holder entry wrong: %+v", last)
	}
	if len(res.SourceHash) != 64 || !strings.Contains(res.SourceVersion, `DIRECTORS="v7"`) {
		t.Fatalf("provenance missing: %+v", res)
	}
	h := (*seen)[0]
	if h.Get("X-Tenant-Id") != "t-1" || h.Get("X-Principal-Id") != "pr-1" || h.Get("X-Legal-Entity-Id") != "le-1" ||
		h.Get("X-Correlation-ID") != "corr-1" || h.Get("X-Request-Id") == "" || h.Get("X-Source-Channel") != "system" {
		t.Fatalf("caller identity/envelope not forwarded: %v", h)
	}
	// Same answers, same hash; different answers, different hash.
	srv2, _ := fake(t, boardBody, capBody, http.StatusOK)
	res2, _ := fetch(NewClient(srv2.URL), domain.RosterIncludeDirectors, domain.RosterIncludeVotingHolders)
	if res2.SourceHash != res.SourceHash {
		t.Fatal("source hash not deterministic")
	}
	srv3, _ := fake(t, strings.Replace(boardBody, "p-2", "p-3", 1), capBody, http.StatusOK)
	res3, _ := fetch(NewClient(srv3.URL), domain.RosterIncludeDirectors, domain.RosterIncludeVotingHolders)
	if res3.SourceHash == res.SourceHash {
		t.Fatal("source hash must change with the register's answer")
	}
}

func TestFetchRoster_EmptyButPresentIsAccepted(t *testing.T) {
	srv, _ := fake(t, `{"directors":[]}`, capBody, http.StatusOK)
	res, err := fetch(NewClient(srv.URL), domain.RosterIncludeDirectors)
	if err != nil || len(res.Entries) != 0 {
		t.Fatalf("explicitly empty board is a fact, not an error: %v %+v", err, res)
	}
}

func TestFetchRoster_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		board, cap string
		status     int
		include    string
	}{
		"non-200":               {boardBody, capBody, http.StatusForbidden, domain.RosterIncludeDirectors},
		"server error":          {boardBody, capBody, http.StatusInternalServerError, domain.RosterIncludeDirectors},
		"not json":              {"<html>", capBody, http.StatusOK, domain.RosterIncludeDirectors},
		"directors key missing": {`{"count":0}`, capBody, http.StatusOK, domain.RosterIncludeDirectors},
		"classes key missing":   {boardBody, `{"reconciled":true}`, http.StatusOK, domain.RosterIncludeVotingHolders},
		"director no person_id": {`{"directors":[{"appointment_id":"a"}]}`, capBody, http.StatusOK, domain.RosterIncludeDirectors},
		"holder no holder_id":   {boardBody, `{"classes":[{"share_class_id":"c","voting_rights":true,"holders":[{"quantity":1}]}]}`, http.StatusOK, domain.RosterIncludeVotingHolders},
	}
	for name, c := range cases {
		srv, _ := fake(t, c.board, c.cap, c.status)
		_, err := fetch(NewClient(srv.URL), c.include)
		if !errors.Is(err, ErrRegisterUnavailable) {
			t.Errorf("%s: want ErrRegisterUnavailable, got %v", name, err)
		}
	}
}

func TestFetchRoster_Unreachable_AndNoLeak(t *testing.T) {
	srv, _ := fake(t, boardBody, capBody, http.StatusOK)
	url := srv.URL
	srv.Close()
	_, err := fetch(NewClient(url), domain.RosterIncludeDirectors)
	if !errors.Is(err, ErrRegisterUnavailable) {
		t.Fatalf("want ErrRegisterUnavailable, got %v", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("error must not leak the internal address: %v", err)
	}
	if _, err := fetch(NewClient(url), "NOPE"); !errors.Is(err, ErrRegisterUnavailable) {
		t.Fatalf("unknown register must fail closed: %v", err)
	}
}
