package clients

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/banking-connector-svc/internal/domain"
)

const publishedVersion = `{"calendar_version_id":"cv1","calendar_code":"GB-EAW","version":3,"effective_from":"2027-01-01","timezone":"Europe/London",
"weekend_days":[0,6],"cutoff_time":null,"status":"PUBLISHED","content_digest":"sha256:ref10",
"holidays":[{"date":"2027-12-25","name":"Christmas Day","observed_rule":"WEEKEND_TO_NEXT_WEEKDAY","observed_date":"2027-12-27"},{"date":"2027-05-03","name":"Early May"}]}`

func ref10(t *testing.T, status int, body string, seen *http.Request) *HolidayCalendarHTTPClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = *r.Clone(context.Background())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewHolidayCalendarHTTPClient(srv.URL + "/")
}

func TestHolidayCalendarReadsThePinnedPublishedVersion(t *testing.T) {
	var seen http.Request
	s, err := ref10(t, http.StatusOK, publishedVersion, &seen).CalendarVersion(context.Background(), "t1", "ops-1", "corr-1", "GB-EAW", 3)
	if err != nil {
		t.Fatal(err)
	}
	if seen.URL.Path != "/v1/calendars/GB-EAW/versions/3" || seen.Header.Get("X-Tenant-Id") != "t1" || seen.Header.Get("X-Principal-Id") != "ops-1" ||
		seen.Header.Get("X-Correlation-ID") != "corr-1" {
		t.Fatalf("%s %v", seen.URL.Path, seen.Header)
	}
	if s.CalendarCode != "GB-EAW" || s.Version != 3 || s.ContentDigest != "sha256:ref10" || s.EffectiveFrom != "2027-01-01" || len(s.WeekendDays) != 2 ||
		len(s.Holidays) != 2 || s.Holidays[0].ObservedOn() != "2027-12-27" || s.Holidays[1].ObservedOn() != "2027-05-03" {
		t.Fatalf("%+v", s)
	}
}

func TestHolidayCalendarFailsClosed(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"draft", http.StatusOK, `{"calendar_code":"GB-EAW","version":3,"effective_from":"2027-01-01","weekend_days":[0,6],"status":"DRAFT","content_digest":"sha256:d"}`, domain.ErrHolidayCalendarMismatch},
		{"missing", http.StatusNotFound, `{}`, ErrHolidayCalendarNotFound},
		{"server error", http.StatusInternalServerError, `{}`, domain.ErrHolidayCalendarUnavailable},
		{"refused", http.StatusUnauthorized, `{}`, domain.ErrHolidayCalendarUnavailable},
		{"not JSON", http.StatusOK, `<html>`, domain.ErrHolidayCalendarUnavailable},
		{"another version", http.StatusOK, `{"calendar_code":"GB-EAW","version":4,"effective_from":"2027-01-01","weekend_days":[0,6],"status":"PUBLISHED","content_digest":"sha256:x"}`, domain.ErrHolidayCalendarUnavailable},
		{"another calendar", http.StatusOK, `{"calendar_code":"GB-SCT","version":3,"effective_from":"2027-01-01","weekend_days":[0,6],"status":"PUBLISHED","content_digest":"sha256:x"}`, domain.ErrHolidayCalendarUnavailable},
		{"no weekend", http.StatusOK, `{"calendar_code":"GB-EAW","version":3,"effective_from":"2027-01-01","status":"PUBLISHED","content_digest":"sha256:x"}`, domain.ErrHolidayCalendarUnavailable},
		{"no digest", http.StatusOK, `{"calendar_code":"GB-EAW","version":3,"effective_from":"2027-01-01","weekend_days":[],"status":"PUBLISHED"}`, domain.ErrHolidayCalendarUnavailable},
		{"no effective date", http.StatusOK, `{"calendar_code":"GB-EAW","version":3,"weekend_days":[],"status":"PUBLISHED","content_digest":"sha256:x"}`, domain.ErrHolidayCalendarUnavailable},
	} {
		var seen http.Request
		s, err := ref10(t, c.status, c.body, &seen).CalendarVersion(context.Background(), "t1", "ops-1", "", "GB-EAW", 3)
		if !errors.Is(err, c.want) || s != nil {
			t.Errorf("%s: %v %+v", c.name, err, s)
		}
	}
	// unreachable
	if _, err := NewHolidayCalendarHTTPClient("http://127.0.0.1:1").CalendarVersion(context.Background(), "t1", "p", "", "GB-EAW", 3); !errors.Is(err, domain.ErrHolidayCalendarUnavailable) {
		t.Errorf("%v", err)
	}
}
