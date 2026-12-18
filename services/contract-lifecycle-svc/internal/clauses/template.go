package clauses

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// Template check outcomes, as clause-template-svc answered.
const (
	TemplateFound    = "FOUND"
	TemplateNotFound = "NOT_FOUND"
	// TemplateUnknown: not asked, not configured, or no usable answer. Never read as found or as missing.
	TemplateUnknown = "UNKNOWN"
)

// TemplateChecker answers whether a template exists in clause-template-svc. A nil TemplateChecker means "not
// configured".
type TemplateChecker interface {
	CheckTemplate(ctx context.Context, tenantID, principalID, templateID string) string
}

// CheckTemplate asks c about templateID. It never fails: any problem is TemplateUnknown, and a nil c is too.
func CheckTemplate(ctx context.Context, c TemplateChecker, tenantID, principalID, templateID string) string {
	if c == nil || strings.TrimSpace(templateID) == "" {
		return TemplateUnknown
	}
	return c.CheckTemplate(ctx, tenantID, principalID, templateID)
}

// CheckTemplate reads one template (GET /v1/templates/{id}). Only that service's own "template not found" counts as
// TemplateNotFound; a 200 must name the template asked for.
func (c *Client) CheckTemplate(ctx context.Context, tenantID, principalID, templateID string) string {
	if c == nil {
		return TemplateUnknown
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/templates/"+url.PathEscape(templateID), nil)
	if err != nil {
		return TemplateUnknown
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	resp, err := c.http.Do(req)
	if err != nil {
		return TemplateUnknown
	}
	defer resp.Body.Close()
	var body struct {
		TemplateID string `json:"template_id"`
		Error      string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	switch resp.StatusCode {
	case http.StatusOK:
		if body.TemplateID == templateID {
			return TemplateFound
		}
	case http.StatusNotFound:
		if body.Error == "template not found" {
			return TemplateNotFound
		}
	}
	return TemplateUnknown
}
