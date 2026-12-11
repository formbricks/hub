package tests

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyContextDeprovisionErasesContextAndRefusesLateDelivery(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("context-erasure").TenantID

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM taxonomy_context_erasure_fences WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
		_, err = harness.db.Exec(ctx, `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})

	input := contextDeliveryInput(tenant, map[string]any{"schemaVersion": 1, "sections": []any{}})
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, nil)
	_, err := repository.NewTenantDataRepository(harness.db, time.Second).DeleteByTenant(t.Context(), tenant)
	require.NoError(t, err)

	var read map[string]any

	readURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/context", url.Values{"tenant_id": {tenant}})
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &read)
	require.Nil(t, read["graph_id"], "deprovision must erase organization-owned business context")
	require.Zero(t, read["configuration_revision"])
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusConflict, nil)
	input["configuration_revision"] = 1000
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusConflict, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &read)
	require.Nil(t, read["graph_id"], "an in-flight newer desired revision must not recreate erased context")
}

func TestTaxonomyContextFeedbackOnlyPurgeRetainsConfiguration(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("context-data-purge").TenantID

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM taxonomy_context_erasure_fences WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
		_, err = harness.db.Exec(ctx, `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})

	input := contextDeliveryInput(tenant, map[string]any{"schemaVersion": 1, "sections": []any{}})

	var before, after map[string]any
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, harness.server.URL+"/v1/taxonomy/context",
		harness.apiKey, input, http.StatusOK, &before)
	_, err := repository.NewTenantDataRepository(harness.db, time.Second).PurgeFeedbackRecordsByTenant(t.Context(), tenant)
	require.NoError(t, err)

	readURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/context", url.Values{"tenant_id": {tenant}})
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &after)
	require.Equal(t, before, after, "removing feedback retains the dataset's reusable context configuration")

	input["configuration_revision"] = 2
	input["graph_revision"] = 2
	input["document"] = map[string]any{"schemaVersion": 1, "sections": []any{}}
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, harness.server.URL+"/v1/taxonomy/context",
		harness.apiKey, input, http.StatusOK, &after)
	require.EqualValues(t, 2, after["configuration_revision"], "feedback-only purge must not install a configuration write fence")
}
