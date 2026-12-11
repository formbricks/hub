package tests

import (
	"maps"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	apiresponse "github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestCuratedRenameRetryReturnsOriginalReceiptAfterAnotherEdit(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("rename-receipt").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + live.topicID.String()
	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
		"label": "Delivery delays", "mutation_id": uuid.New(),
	}

	var renamed models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, endpoint, harness.apiKey, input, http.StatusOK, &renamed)
	require.Equal(t, live.topicID, renamed.Node.ID)
	require.Equal(t, int64(2), renamed.Revision)

	var added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
			"parent_id": live.rootID, "label": "Another topic", "mutation_id": uuid.New(),
		}, http.StatusCreated, &added)
	require.Equal(t, int64(3), added.Revision)

	var replay models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, endpoint, harness.apiKey, input, http.StatusOK, &replay)
	require.Equal(t, renamed, replay, "a retry returns its original response, not an unrelated edit's revision")

	for _, entry := range []struct {
		name, field string
		value       any
		endpoint    string
	}{
		{"changed label", "label", "Billing", endpoint},
		{"changed actor", "actor_id", "another-analyst", endpoint},
		{"changed topic", "label", "Delivery delays", harness.server.URL + "/v1/taxonomy/topics/" + live.subtopicID.String()},
	} {
		t.Run(entry.name, func(t *testing.T) {
			changed := maps.Clone(input)
			changed[entry.field] = entry.value

			problem := requestTaxonomyProblem(ctx, t, http.MethodPatch, entry.endpoint, harness.apiKey, changed,
				http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
			require.Contains(t, problem.Detail, "mutation ID belongs to a different curation request")
		})
	}

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(3), tree.Revision)
	renamedTopic := findTaxonomyNode(tree.Root, func(node models.TaxonomyNode) bool { return node.ID == live.topicID })
	require.NotNil(t, renamedTopic)
	require.Equal(t, "Delivery delays", renamedTopic.Label)
}
