package tests

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/datatypes"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/pkg/database"
)

func TestWebhooksRepository_ListEnabledForEventTypeAndTenant(t *testing.T) {
	ctx := context.Background()
	urlPrefix := "https://tenant-scope.test/" + uuid.NewString() + "/"

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabaseURL
	}

	t.Setenv("API_KEY", testAPIKey)
	t.Setenv("DATABASE_URL", databaseURL)

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL,
		database.WithPoolConfig(cfg.Database.PoolConfig()),
	)
	require.NoError(t, err)

	defer db.Close()

	cleanupRepositoryWebhookScopeTestRows := func() {
		_, cleanupErr := db.Exec(ctx, "DELETE FROM webhooks WHERE url LIKE $1", urlPrefix+"%")
		require.NoError(t, cleanupErr)
	}

	cleanupRepositoryWebhookScopeTestRows()
	defer cleanupRepositoryWebhookScopeTestRows()

	repo := repository.NewWebhooksRepository(db)
	tenantA := "repo-scope-tenant-a"
	tenantB := "repo-scope-tenant-b"
	disabled := false
	feedbackCreated := []datatypes.EventType{datatypes.FeedbackRecordCreated}
	feedbackUpdated := []datatypes.EventType{datatypes.FeedbackRecordUpdated}

	tenantAWebhook := createWebhookForRepositoryScopeTest(ctx, t, repo, urlPrefix, "tenant-a", &tenantA, feedbackCreated)
	tenantBWebhook := createWebhookForRepositoryScopeTest(ctx, t, repo, urlPrefix, "tenant-b", &tenantB, feedbackCreated)
	disabledTenantAWebhook := createWebhookForRepositoryScopeTest(ctx, t, repo, urlPrefix, "disabled-a", &tenantA, feedbackCreated)
	_, err = repo.Update(ctx, disabledTenantAWebhook.ID, &models.UpdateWebhookRequest{Enabled: &disabled})
	require.NoError(t, err)

	createWebhookForRepositoryScopeTest(ctx, t, repo, urlPrefix, "updated-only-a", &tenantA, feedbackUpdated)

	tenantAWebhooks, err := repo.ListEnabledForEventTypeAndTenant(ctx, datatypes.FeedbackRecordCreated.String(), &tenantA)
	require.NoError(t, err)
	assertRepositoryScopeWebhookIDs(t, tenantAWebhooks, urlPrefix, map[uuid.UUID]bool{
		tenantAWebhook.ID: true,
	})

	tenantBWebhooks, err := repo.ListEnabledForEventTypeAndTenant(ctx, datatypes.FeedbackRecordCreated.String(), &tenantB)
	require.NoError(t, err)
	assertRepositoryScopeWebhookIDs(t, tenantBWebhooks, urlPrefix, map[uuid.UUID]bool{
		tenantBWebhook.ID: true,
	})

	tenantlessWebhooks, err := repo.ListEnabledForEventTypeAndTenant(ctx, datatypes.FeedbackRecordCreated.String(), nil)
	require.NoError(t, err)
	assertRepositoryScopeWebhookIDs(t, tenantlessWebhooks, urlPrefix, map[uuid.UUID]bool{})
}

func TestWebhooksRepository_DeleteReturnsDeletedWebhook(t *testing.T) {
	ctx := context.Background()
	urlPrefix := "https://tenant-delete.test/" + uuid.NewString() + "/"

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabaseURL
	}

	t.Setenv("API_KEY", testAPIKey)
	t.Setenv("DATABASE_URL", databaseURL)

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL,
		database.WithPoolConfig(cfg.Database.PoolConfig()),
	)
	require.NoError(t, err)

	defer db.Close()

	cleanupRepositoryWebhookDeleteTestRows := func() {
		_, cleanupErr := db.Exec(ctx, "DELETE FROM webhooks WHERE url LIKE $1", urlPrefix+"%")
		require.NoError(t, cleanupErr)
	}

	cleanupRepositoryWebhookDeleteTestRows()
	defer cleanupRepositoryWebhookDeleteTestRows()

	repo := repository.NewWebhooksRepository(db)
	tenantID := "repo-delete-tenant"
	webhook := createWebhookForRepositoryScopeTest(
		ctx, t, repo, urlPrefix, "delete-returning", &tenantID, []datatypes.EventType{datatypes.WebhookDeleted},
	)

	deleted, err := repo.Delete(ctx, webhook.ID)
	require.NoError(t, err)
	require.NotNil(t, deleted)
	require.NotNil(t, deleted.TenantID)
	assert.Equal(t, webhook.ID, deleted.ID)
	assert.Equal(t, tenantID, *deleted.TenantID)

	_, err = repo.GetByID(ctx, webhook.ID)
	assert.ErrorIs(t, err, huberrors.ErrNotFound)
}

// TestWebhooksRepository_ListAfterCursorPagesThroughTiedTimestamps walks the webhooks cursor
// endpoint through records that share created_at, which is the shape the keyset predicate's id
// tiebreak exists for. Pagination must return every webhook once, in created_at DESC, id ASC
// order (ENG-4047).
func TestWebhooksRepository_ListAfterCursorPagesThroughTiedTimestamps(t *testing.T) {
	ctx := context.Background()
	urlPrefix := "https://cursor-page.test/" + uuid.NewString() + "/"

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabaseURL
	}

	t.Setenv("API_KEY", testAPIKey)
	t.Setenv("DATABASE_URL", databaseURL)

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL,
		database.WithPoolConfig(cfg.Database.PoolConfig()),
	)
	require.NoError(t, err)

	defer db.Close()

	cleanup := func() {
		_, cleanupErr := db.Exec(ctx, "DELETE FROM webhooks WHERE url LIKE $1", urlPrefix+"%")
		require.NoError(t, cleanupErr)
	}

	cleanup()
	defer cleanup()

	repo := repository.NewWebhooksRepository(db)
	tenantID := "repo-cursor-page-tenant"
	eventTypes := []datatypes.EventType{datatypes.FeedbackRecordCreated}

	const (
		groups   = 3
		perGroup = 3
		pageSize = 2
	)

	type seededWebhook struct {
		createdAt time.Time
		id        uuid.UUID
	}

	seeded := make([]seededWebhook, 0, groups*perGroup)

	for group := range groups {
		createdAt := time.Date(2026, 6, 1+group, 12, 0, 0, 0, time.UTC)

		for member := range perGroup {
			webhook := createWebhookForRepositoryScopeTest(
				ctx, t, repo, urlPrefix, fmt.Sprintf("g%d-%d", group, member), &tenantID, eventTypes,
			)

			_, err = db.Exec(ctx, `UPDATE webhooks SET created_at = $2 WHERE id = $1`, webhook.ID, createdAt)
			require.NoError(t, err)

			seeded = append(seeded, seededWebhook{createdAt: createdAt, id: webhook.ID})
		}
	}

	slices.SortFunc(seeded, func(left, right seededWebhook) int {
		if !left.createdAt.Equal(right.createdAt) {
			if left.createdAt.After(right.createdAt) {
				return -1
			}

			return 1
		}

		return bytes.Compare(left.id[:], right.id[:])
	})

	want := make([]uuid.UUID, len(seeded))
	for i, webhook := range seeded {
		want[i] = webhook.id
	}

	filters := &models.ListWebhooksFilters{TenantID: &tenantID, Limit: pageSize}

	seen := make([]uuid.UUID, 0, len(want))

	page, hasMore, err := repo.List(ctx, filters)
	require.NoError(t, err)

	for {
		for _, webhook := range page {
			seen = append(seen, webhook.ID)
		}

		if !hasMore {
			break
		}

		last := page[len(page)-1]

		page, hasMore, err = repo.ListAfterCursor(ctx, filters, last.CreatedAt, last.ID)
		require.NoError(t, err)
		require.NotEmpty(t, page, "hasMore must not be true with an empty page")
	}

	assert.Equal(t, want, seen, "pages must follow created_at DESC, id ASC and return every webhook once")
}

func createWebhookForRepositoryScopeTest(
	ctx context.Context,
	t *testing.T,
	repo *repository.WebhooksRepository,
	urlPrefix string,
	path string,
	tenantID *string,
	eventTypes []datatypes.EventType,
) *models.Webhook {
	t.Helper()

	webhook, err := repo.Create(ctx, &models.CreateWebhookRequest{
		URL:        urlPrefix + path,
		SigningKey: "whsec_abcdefghijklmnopqrstuvwxyz123456",
		TenantID:   tenantID,
		EventTypes: eventTypes,
	})
	require.NoError(t, err)

	return webhook
}

func assertRepositoryScopeWebhookIDs(t *testing.T, webhooks []models.Webhook, urlPrefix string, wantIDs map[uuid.UUID]bool) {
	t.Helper()

	gotIDs := make(map[uuid.UUID]bool, len(webhooks))
	for _, webhook := range webhooks {
		if !strings.HasPrefix(webhook.URL, urlPrefix) {
			continue
		}

		if !wantIDs[webhook.ID] {
			t.Fatalf("unexpected scoped test webhook returned: %+v", webhook)
		}

		gotIDs[webhook.ID] = true
	}

	assert.Len(t, gotIDs, len(wantIDs), "webhooks = %+v", webhooks)

	for id := range wantIDs {
		assert.True(t, gotIDs[id], "missing webhook %s in %+v", id, webhooks)
	}
}
