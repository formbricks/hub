package tests

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestMergeRefusesAliasesOutsideComputeContractAtomically(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("merge-alias-contract")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")

	aliases := make([]string, 1000)
	for index := range aliases {
		aliases[index] = fmt.Sprintf("Legacy synonym %04d", index)
	}

	var target uuid.UUID

	err := harness.db.QueryRow(t.Context(), `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,original_label,level,matching_synonyms)
 VALUES($1,$2,'branch','Billing','Billing',1,$3) RETURNING id`, tree.runID, tree.rootID, aliases).Scan(&target)
	require.NoError(t, err)
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + tree.leafID.String() + "/merge"
	body := map[string]any{
		"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1, "mutation_id": uuid.New(), "target_id": target,
	}
	problem := requestTaxonomyProblem(t.Context(), t, http.MethodPost, endpoint, harness.apiKey, body,
		http.StatusBadRequest, response.CodeValidation, response.ProblemTypeValidation)
	assertTaxonomyInvalidParam(t, problem, "matching_synonyms", "1000")

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.EqualValues(t, 1, current.Revision)
	survivor := findTaxonomyNode(current.Root, func(node models.TaxonomyNode) bool { return node.ID == target })
	require.NotNil(t, survivor)
	require.Equal(t, aliases, survivor.MatchingSynonyms)

	source := findTaxonomyNode(current.Root, func(node models.TaxonomyNode) bool { return node.ID == tree.leafID })
	require.NotNil(t, source, "a refused merge must not hide or redirect its source")
	require.Equal(t, "Access leaf", source.Label)
	// A supported deduplicated merge at the exact capacity still succeeds.
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+tree.leafID.String(), harness.apiKey,
		map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1, "mutation_id": uuid.New(), "label": aliases[0],
		}, http.StatusOK, nil)

	body["expected_revision"] = 2
	body["mutation_id"] = uuid.New()

	var merged models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, harness.apiKey, body, http.StatusOK, &merged)
	require.Equal(t, target, merged.Node.ID)
	require.EqualValues(t, 3, merged.Revision)
	require.Equal(t, aliases, merged.Node.MatchingSynonyms)
}
