package tests

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyFixtureCleanupOutlivesTheTestContext(t *testing.T) {
	db := taxonomyTestDB(t)
	tenant := uniqueDirectoryTaxonomyScope("fixture-cleanup").TenantID
	ctx := context.Background()
	cleanupTaxonomyTenant(ctx, t, db, tenant)
	t.Run("the child test finishes", func(t *testing.T) {
		cleanupTaxonomyTenant(t.Context(), t, db, tenant)
		insertScopeFeedbackRecord(t.Context(), t, db, models.TaxonomyScope{
			TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	})

	var remaining int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM feedback_records WHERE tenant_id=$1`, tenant).Scan(&remaining))
	require.Zero(t, remaining, "cleanup must erase the fixture after its test context is canceled")
}
