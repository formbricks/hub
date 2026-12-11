package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestRemovalRefusesToExceedTheCompleteDiscoveryExclusionContract(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("removal-discovery-capacity")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	_, err := harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_exclusions(tenant_id,run_id,topic_id,label,label_hash)
 SELECT $1,$2,$3,label,encode(sha256(convert_to(label,'UTF8')),'hex')
 FROM (SELECT 'Retired meaning '||number AS label FROM generate_series(1,10000) number) terms`,
		tenant, tree.runID, tree.leafID)
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodDelete, harness.server.URL+"/v1/taxonomy/topics/"+tree.topicID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1, "mutation_id": uuid.New(),
		}, http.StatusBadRequest, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.EqualValues(t, 1, current.Revision)
	require.Len(t, current.Root.Children, 1)
	require.Equal(t, tree.topicID, current.Root.Children[0].ID)

	var retained int

	err = harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_topic_exclusions WHERE tenant_id=$1 AND run_id=$2`,
		tenant, tree.runID).Scan(&retained)
	require.NoError(t, err)
	require.Equal(t, 10000, retained, "rejection must neither truncate historical meanings nor retain newly inserted ones")
}
