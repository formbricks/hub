package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyLegacyRenameCannotEditInvisibleDirectoryRoot(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("legacy-root-guard")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	problem := requestTaxonomyProblem(t.Context(), t, http.MethodPatch,
		harness.server.URL+"/v1/taxonomy/nodes/"+tree.rootID.String(), harness.apiKey,
		map[string]any{
			"tenant_id": tenant,
			"actor_id":  "analyst",
			"label":     "Changed root",
		},
		http.StatusBadRequest, response.CodeValidation, response.ProblemTypeValidation)
	assertTaxonomyInvalidParam(t, problem, "topic_id", "non-root")

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.Equal(t, int64(1), current.Revision)
	require.NotEqual(t, "Changed root", current.Root.Label)
}

func TestTaxonomyLegacyRenameRefusesSiblingCollisionAndKeepsNoop(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("legacy-sibling-guard")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	addTopicBranch(t.Context(), t, harness.db, tree.runID, tree.rootID, "Billing", "Invoices")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	endpoint := harness.server.URL + "/v1/taxonomy/nodes/" + tree.topicID.String()
	problem := requestTaxonomyProblem(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey,
		map[string]any{
			"tenant_id": tenant,
			"actor_id":  "analyst",
			"label":     "  bILLING  ",
		},
		http.StatusConflict, response.CodeConflict, response.ProblemTypeConflict)
	require.Contains(t, problem.Detail, "already exists")
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey,
		map[string]any{
			"tenant_id": tenant,
			"actor_id":  "analyst",
			"label":     "Product",
		}, http.StatusOK, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.Equal(t, int64(1), current.Revision)

	labels := make([]string, 0, len(current.Root.Children))
	for _, node := range current.Root.Children {
		labels = append(labels, node.Label)
	}

	require.ElementsMatch(t, []string{"Product", "Billing"}, labels)
}

func TestTaxonomyLegacyRecordReadRejectsDescendantOfRemovedAncestor(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("legacy-hidden-records")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	visible := addTopicBranch(t.Context(), t, harness.db, tree.runID, tree.rootID, "Billing", "Invoices")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	// Previous releases retired only the chosen parent; no adoption/edit runs before this read.
	_, err := harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET removed_at=NOW(),removed_by='previous-release'
 WHERE id=$1 AND run_id=$2`, tree.topicID, tree.runID)
	require.NoError(t, err)
	requestTaxonomyProblem(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/nodes/"+tree.leafID.String()+"/records", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusNotFound, response.CodeNotFound, response.ProblemTypeNotFound)

	var empty models.TaxonomyNodeRecordsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/nodes/"+visible.leafID.String()+"/records", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &empty)
	require.Empty(t, empty.Data)
}
