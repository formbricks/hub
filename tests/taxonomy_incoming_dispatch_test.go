package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyIncomingInventoryIsBoundedAndMakesProgress(t *testing.T) {
	db := taxonomyTestDB(t)
	prefix := "incoming-inventory-" + uuid.NewString() + "-"

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, table := range []string{"taxonomy_runs", "feedback_records", "tenant_settings"} {
			_, err := db.Exec(ctx, `DELETE FROM `+table+` WHERE tenant_id LIKE $1`, prefix+"%")
			require.NoError(t, err)
		}
	})
	_, err := db.Exec(t.Context(), `WITH tenants AS MATERIALIZED(
 SELECT $1::text||lpad(i::text,4,'0') AS tenant_id FROM generate_series(1,$2) i
 ), runs AS(
 INSERT INTO taxonomy_runs(tenant_id,scope_type,source_type,source_id,field_id,status)
 SELECT tenant_id,'directory','','','','succeeded' FROM tenants RETURNING id,tenant_id
 ), active AS(
 INSERT INTO taxonomy_active_runs(tenant_id,scope_type,source_type,source_id,field_id,run_id)
 SELECT tenant_id,'directory','','','',id FROM runs
 ), settings AS(
 INSERT INTO tenant_settings(tenant_id,settings)
 SELECT tenant_id,'{"taxonomy_automation_enabled":true}'::jsonb FROM tenants
 ) INSERT INTO feedback_records(tenant_id,source_type,field_id,field_type,value_text,submission_id)
 SELECT tenant_id,'api','feedback','text','Login was confusing',tenant_id FROM tenants`,
		prefix, models.TaxonomyDispatchLimit+1)
	require.NoError(t, err)

	jobs := repository.NewTaxonomyJobsRepository(db)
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
