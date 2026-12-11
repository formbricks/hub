package tests

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTopicAddRejectsAggregateEncodedVocabularyAtomically(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("aggregate-vocabulary")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	// Every topic and alias is individually valid; escaping makes the aggregate exceed transport capacity.
	aliases := make([]string, 1000)
	for index := range aliases {
		aliases[index] = fmt.Sprintf("%04d", index) + strings.Repeat("\x01", 2040)
	}

	_, err := harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET matching_synonyms=$2 WHERE id=$1`, tree.topicID, aliases)
	require.NoError(t, err)
	_, err = harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET matching_synonyms=$2 WHERE id=$1`, tree.subtopicID, aliases[:118])
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1,
			"mutation_id": uuid.New(), "parent_id": tree.rootID, "label": "Billing",
		}, http.StatusCreated, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 2,
			"mutation_id": uuid.New(), "parent_id": tree.rootID, "label": "New " + strings.Repeat("😀", 2044),
		}, http.StatusBadRequest, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.EqualValues(t, 2, current.Revision)
	require.Len(t, current.Root.Children, 2)
	require.Equal(t, aliases, current.Root.Children[0].MatchingSynonyms)
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+tree.leafID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 2,
			"mutation_id": uuid.New(), "label": "New " + strings.Repeat("😀", 2044),
		}, http.StatusBadRequest, nil)
	// A changed label can replace legacy matching vocabulary and restore supported processing.
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+tree.topicID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 2,
			"mutation_id": uuid.New(), "label": "Product experience",
		}, http.StatusOK, nil)
}
