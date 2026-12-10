package tests

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyIncomingInventoryIsBoundedAndMakesProgress(t *testing.T) {
	db := taxonomyTestDB(t)
	prefix := seedIncomingInventoryDatasets(t, db, models.TaxonomyDispatchLimit+1)

	jobs := repository.NewTaxonomyJobsRepository(db, models.DefaultTaxonomyProcessingLimits())
	first, err := jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Len(t, first, models.TaxonomyDispatchLimit)

	seen := make(map[string]bool, len(first))
	for _, tenant := range first {
		require.Contains(t, tenant, prefix)
		require.False(t, seen[tenant])
		seen[tenant] = true
	}
	// A completed source receipt leaves the inventory, allowing the next dataset through.
	_, err = db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1`, first[0])
	require.NoError(t, err)
	second, err := jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Len(t, second, models.TaxonomyDispatchLimit)
	require.NotContains(t, second, first[0])

	var admitted bool
	for _, tenant := range second {
		admitted = admitted || !seen[tenant]
	}

	require.True(t, admitted, "the dataset beyond the sweep limit must not be lost")
}
