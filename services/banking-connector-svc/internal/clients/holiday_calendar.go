package clients

// REF-10 holiday calendars (jurisdiction-rules-svc), read when a rail calendar profile is proposed (tracker TR-15b4a;
// SPEC_DEVIATIONS B19). The profile pins one published version; this client reads exactly that version so its snapshot
// can be stored with the profile. Fail closed: any transport, status or decoding problem is "unavailable", never an
// empty calendar.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"zoiko.io/banking-connector-svc/internal/domain"
)

// ErrHolidayCalendarNotFound: REF-10 has no such calendar or version.
var ErrHolidayCalendarNotFound = errors.New("REF-10 has no such holiday calendar version")

// HolidayCalendarClient reads one REF-10 business calendar version.
type HolidayCalendarClient interface {
	// CalendarVersion returns the version as a snapshot. It is domain.ErrHolidayCalendarMismatch when the version is not
	// PUBLISHED, ErrHolidayCalendarNotFound when it does not exist, domain.ErrHolidayCalendarUnavailable otherwise.
	CalendarVersion(ctx context.Context, tenantID, principalID, correlationID, code string, version int) (*domain.HolidayCalendarSnapshot, error)
}

// HolidayCalendarHTTPClient calls GET {base}/v1/calendars/{code}/versions/{version}.
type HolidayCalendarHTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewHolidayCalendarHTTPClient builds the client; baseURL is jurisdiction-rules-svc's (JURISDICTION_RULES_URL).
func NewHolidayCalendarHTTPClient(baseURL string) *HolidayCalendarHTTPClient {
	return &HolidayCalendarHTTPClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 3 * time.Second}}
}

type ref10Version struct {
	CalendarCode  string `json:"calendar_code"`
	Version       int    `json:"version"`
	EffectiveFrom string `json:"effective_from"`
	Timezone      string `json:"timezone"`
	WeekendDays   *[]int `json:"weekend_days"`
	Status        string `json:"status"`
	ContentDigest string `json:"content_digest"`
	Holidays      []struct {
		Date         string `json:"date"`
		Name         string `json:"name"`
		ObservedDate string `json:"observed_date"`
	} `json:"holidays"`
}

func (c *HolidayCalendarHTTPClient) CalendarVersion(ctx context.Context, tenantID, principalID, correlationID, code string, version int) (*domain.HolidayCalendarSnapshot, error) {
	target := c.baseURL + "/v1/calendars/" + url.PathEscape(code) + "/versions/" + strconv.Itoa(version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, domain.ErrHolidayCalendarUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	if correlationID != "" {
		req.Header.Set("X-Correlation-ID", correlationID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrHolidayCalendarUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, ErrHolidayCalendarNotFound
	default:
		return nil, domain.ErrHolidayCalendarUnavailable
	}
	var v ref10Version
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&v); err != nil {
		return nil, domain.ErrHolidayCalendarUnavailable
	}
	if v.CalendarCode != code || v.Version != version || v.ContentDigest == "" || v.WeekendDays == nil || v.EffectiveFrom == "" {
		return nil, domain.ErrHolidayCalendarUnavailable
	}
	// A draft can still change; only a published version is immutable and may be pinned.
	if v.Status != "PUBLISHED" {
		return nil, fmt.Errorf("%w: %s version %d is %s, not PUBLISHED", domain.ErrHolidayCalendarMismatch, code, version, v.Status)
	}
	s := &domain.HolidayCalendarSnapshot{
		CalendarCode: v.CalendarCode, Version: v.Version, ContentDigest: v.ContentDigest, EffectiveFrom: v.EffectiveFrom,
		Timezone: v.Timezone, WeekendDays: append([]int{}, (*v.WeekendDays)...), Holidays: make([]domain.SnapshotHoliday, 0, len(v.Holidays)),
	}
	for _, h := range v.Holidays {
		s.Holidays = append(s.Holidays, domain.SnapshotHoliday{Date: h.Date, Name: h.Name, ObservedDate: h.ObservedDate})
	}
	return s, nil
}
