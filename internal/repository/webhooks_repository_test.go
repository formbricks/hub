package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/datatypes"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestListEnabledForEventTypeAndTenantQuery(t *testing.T) {
	tenantID := "tenant-a"

	tests := []struct {
		name               string
		tenantID           *string
		wantArgs           []any
		wantTenantClause   string
		rejectTenantClause string
	}{
		{
			name:               "scoped event matches same tenant webhooks only",
			tenantID:           &tenantID,
			wantArgs:           []any{datatypes.FeedbackRecordCreated.String(), tenantID},
			wantTenantClause:   "AND tenant_id = $2",
			rejectTenantClause: "tenant_id IS NULL",
		},
		{
			name:               "tenant-less event matches no webhooks",
			tenantID:           nil,
			wantArgs:           []any{datatypes.FeedbackRecordCreated.String()},
			wantTenantClause:   "AND FALSE",
			rejectTenantClause: "tenant_id = $2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query, args := listEnabledForEventTypeAndTenantQuery(datatypes.FeedbackRecordCreated.String(), tt.tenantID)

			require.Equal(t, tt.wantArgs, args)
			assert.Contains(t, query, "WHERE enabled = true")
			assert.Contains(t, query, "event_types IS NULL OR event_types = '{}' OR event_types @> ARRAY[$1]::VARCHAR(64)[]")
			assert.Contains(t, query, tt.wantTenantClause)
			assert.NotContains(t, query, tt.rejectTenantClause)
			assert.True(t, strings.HasSuffix(strings.TrimSpace(query), "ORDER BY id"))
		})
	}
}

// TestBuildWebhookListAfterCursorQuery_UsesSargableDescendingKeyset pins the keyset predicate
// rendered for the webhooks cursor page. The redundant `created_at <= $t` bound is what lets
// idx_webhooks_tenant_created_at_id start its scan at the cursor (ENG-4047); a semantically
// equivalent OR-only predicate would still page correctly and pass every result test.
func TestBuildWebhookListAfterCursorQuery_UsesSargableDescendingKeyset(t *testing.T) {
	cursorTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cursorID := uuid.Must(uuid.NewV7())
	tenantID := "tenant-a"
	enabled := true

	t.Run("with filters", func(t *testing.T) {
		query, args, limit := buildWebhookListAfterCursorQuery(
			&models.ListWebhooksFilters{Enabled: &enabled, TenantID: &tenantID, Limit: 10},
			cursorTime, cursorID,
		)

		assert.Equal(t, 10, limit)
		assert.True(t, strings.HasSuffix(query,
			" WHERE enabled = $1 AND tenant_id = $2"+
				" AND (created_at <= $3 AND (created_at <> $3 OR id > $4))"+
				" ORDER BY created_at DESC, id ASC LIMIT $5"), query)
		assert.Equal(t, []any{enabled, tenantID, cursorTime, cursorID, 11}, args)
	})

	t.Run("without filters and default limit", func(t *testing.T) {
		query, args, limit := buildWebhookListAfterCursorQuery(&models.ListWebhooksFilters{}, cursorTime, cursorID)

		assert.Equal(t, 100, limit)
		assert.True(t, strings.HasSuffix(query,
			" WHERE (created_at <= $1 AND (created_at <> $1 OR id > $2))"+
				" ORDER BY created_at DESC, id ASC LIMIT $3"), query)
		assert.Equal(t, []any{cursorTime, cursorID, 101}, args)
	})
}

func TestWebhooksRepository_CreateValidatesTenantBoundary(t *testing.T) {
	emptyTenantID := ""
	whitespaceTenantID := " \t\n "

	tests := []struct {
		name string
		req  *models.CreateWebhookRequest
	}{
		{
			name: "nil request",
		},
		{
			name: "nil tenant",
			req:  &models.CreateWebhookRequest{},
		},
		{
			name: "empty tenant",
			req:  &models.CreateWebhookRequest{TenantID: &emptyTenantID},
		},
		{
			name: "whitespace tenant",
			req:  &models.CreateWebhookRequest{TenantID: &whitespaceTenantID},
		},
	}

	repo := NewWebhooksRepository(nil)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhook, err := repo.Create(context.Background(), tt.req)

			require.Nil(t, webhook)
			require.Error(t, err)
			assert.ErrorIs(t, err, huberrors.ErrValidation)
		})
	}
}
