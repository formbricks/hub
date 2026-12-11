package tests

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyContextGraphIdentityUsesUnicodeCharacters(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("context-unicode-identity")

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})

	endpoint := harness.server.URL + "/v1/taxonomy/context"
	graph := strings.Repeat("🧩", 255)
	input := map[string]any{
		"tenant_id": tenant, "configuration_revision": 1, "graph_id": graph, "graph_revision": 1,
		"document": map[string]any{"schemaVersion": 1, "sections": []any{}},
	}

	var applied map[string]any
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &applied)
	require.Equal(t, graph, applied["graph_id"])
	input["graph_id"] = graph + "x"
	input["configuration_revision"] = 2
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusBadRequest, nil)

	var read map[string]any
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/context", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &read)
	require.Equal(t, graph, read["graph_id"])
	require.EqualValues(t, 1, read["configuration_revision"])
}
