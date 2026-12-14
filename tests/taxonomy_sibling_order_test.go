package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTopicAddAppendsAfterMaximumLegacySiblingOrder(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("legacy-add-order")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET sort_order=2147483647 WHERE id=$1`, tree.topicID)
	require.NoError(t, err)

	var earlier uuid.UUID

	err = harness.db.QueryRow(t.Context(), `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,level,sort_order) VALUES($1,$2,'branch','Earlier sibling',1,42) RETURNING id`,
		tree.runID, tree.rootID).Scan(&earlier)
	require.NoError(t, err)
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)

	var added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1,
			"mutation_id": uuid.New(), "parent_id": tree.rootID, "label": "Billing",
		}, http.StatusCreated, &added)
	require.EqualValues(t, 2, added.Revision)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	require.Len(t, current.Root.Children, 3)
	require.Equal(t, earlier, current.Root.Children[0].ID)
	require.Equal(t, tree.topicID, current.Root.Children[1].ID)
	require.Equal(t, added.Node.ID, current.Root.Children[2].ID)
}

func TestTopicMoveAppendsAfterMaximumLegacySiblingOrder(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("legacy-move-order")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")

	var target, existing uuid.UUID

	err := harness.db.QueryRow(t.Context(), `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,level) VALUES($1,$2,'branch','Billing',1) RETURNING id`,
		tree.runID, tree.rootID).Scan(&target)
	require.NoError(t, err)
	err = harness.db.QueryRow(t.Context(), `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,level,sort_order) VALUES($1,$2,'branch','Invoices',2,2147483647) RETURNING id`,
		tree.runID, target).Scan(&existing)
	require.NoError(t, err)
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)

	var moved models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost,
		harness.server.URL+"/v1/taxonomy/topics/"+tree.subtopicID.String()+"/move", harness.apiKey,
		map[string]any{
			"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1,
			"mutation_id": uuid.New(), "parent_id": target,
		}, http.StatusOK, &moved)
	require.Equal(t, tree.subtopicID, moved.Node.ID)
	require.Equal(t, target, *moved.Node.ParentID)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &current)
	branch := findTaxonomyNode(current.Root, func(node models.TaxonomyNode) bool { return node.ID == target })
	require.NotNil(t, branch)
	require.Len(t, branch.Children, 2)
	require.Equal(t, existing, branch.Children[0].ID)
	require.Equal(t, tree.subtopicID, branch.Children[1].ID)
	require.Equal(t, tree.detailID, branch.Children[1].Children[0].ID)
}
