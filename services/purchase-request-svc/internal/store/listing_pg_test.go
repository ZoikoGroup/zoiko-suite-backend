package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/purchase-request-svc/internal/domain"
)

// Needs Postgres (see openTestPool): filters, total, paging and the summary.
func TestListRequestsPage_FiltersTotalAndSummary(t *testing.T) {
	f := setup(t)
	f.create(t)
	f.create(t)
	pending := f.create(t)
	_, err := f.move(t, pending, []domain.RequestStatus{domain.RequestStatusDraft}, domain.RequestStatusPending, "requester")
	require.NoError(t, err)

	all, total, err := f.s.ListRequestsPage(f.ctx, domain.ListRequestsFilter{TenantID: f.tid})
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Len(t, all, 3, "no limit returns every match")

	page, total, err := f.s.ListRequestsPage(f.ctx, domain.ListRequestsFilter{TenantID: f.tid, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 3, total, "total ignores the page size")
	assert.Len(t, page, 2)

	_, total, err = f.s.ListRequestsPage(f.ctx, domain.ListRequestsFilter{TenantID: f.tid, Statuses: []string{"PENDING_APPROVAL"}})
	require.NoError(t, err)
	assert.Equal(t, 1, total)

	_, total, err = f.s.ListRequestsPage(f.ctx, domain.ListRequestsFilter{TenantID: f.tid, Query: "LAPTOP"})
	require.NoError(t, err)
	assert.Equal(t, 3, total, "case-insensitive description match")

	sum, err := f.s.SummarizeRequests(f.ctx, f.tid, "", 10000, 7, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 3, sum.Total)
	assert.Equal(t, 2, sum.Draft)
	assert.Equal(t, 1, sum.PendingApproval)
	assert.Equal(t, 1, sum.PendingAboveThreshold, "49000 EUR exceeds a 10000 threshold")
	assert.Equal(t, 49000.0, sum.PendingValueByCurrency["EUR"])
}
