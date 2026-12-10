package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestCurationReceiptCapacityPreservesRetriesAndRollsBackNewEdits(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("curation-capacity").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenant, tree.runID)
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + tree.topicID.String()
	body := map[string]any{
		"tenant_id": tenant, "actor_id": "analyst", "expected_revision": 1,
		"label": "Delivery", "mutation_id": uuid.New(),
	}

	var original models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, endpoint, harness.apiKey, body, http.StatusOK, &original)
	// Arrange a full durable receipt inventory without spending 10,000 HTTP edits.
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_curation_mutations
 (tenant_id,run_id,mutation_id,operation,request_hash,response)
 SELECT $1,$2,gen_random_uuid(),'rename','fixture','{}'::jsonb FROM generate_series(1,9999)`, tenant, tree.runID)
	require.NoError(t, err)

	var replay models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, endpoint, harness.apiKey, body, http.StatusOK, &replay)
	require.Equal(t, original, replay)

	body["mutation_id"], body["expected_revision"], body["label"] = uuid.New(), 2, "Must roll back"
	requestTaxonomyJSON(ctx, t, http.MethodPatch, endpoint, harness.apiKey, body, http.StatusBadRequest, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, harness.server.URL+"/v1/taxonomy/topics?tenant_id="+tenant,
		harness.apiKey, nil, http.StatusOK, &current)
	require.Equal(t, int64(2), current.Revision)
	require.Equal(t, "Delivery", current.Root.Children[0].Label)
}

func TestCurationReceiptStorageBudgetPreservesLiveTree(t *testing.T) {
	for _, scenario := range []string{"receipt_bytes", "inventory_bytes"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			harness := setupTaxonomyAPIServer(t)
			tenant := uniqueDirectoryTaxonomyScope("curation-bytes").TenantID
			cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
			tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
			activateDirectoryRun(ctx, t, harness.db, tenant, tree.runID)

			if scenario == "receipt_bytes" {
				_, err := harness.db.Exec(ctx, `UPDATE taxonomy_nodes SET label=repeat('x',4194304) WHERE id=$1`, tree.subtopicID)
				require.NoError(t, err)
			} else {
				_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_curation_mutations
 (tenant_id,run_id,mutation_id,operation,request_hash,response)
 VALUES($1,$2,gen_random_uuid(),'rename','fixture',jsonb_build_object('fixture',repeat('x',67108864)))`, tenant, tree.runID)
				require.NoError(t, err)
			}

			requestTaxonomyJSON(ctx, t, http.MethodPost,
				harness.server.URL+"/v1/taxonomy/topics/"+tree.subtopicID.String()+"/move", harness.apiKey,
				map[string]any{
					"tenant_id": tenant, "actor_id": "manager", "expected_revision": 1,
					"mutation_id": uuid.New(), "parent_id": tree.rootID,
				}, http.StatusBadRequest, nil)

			var current models.TaxonomyTopicsResponse
			requestTaxonomyJSON(ctx, t, http.MethodGet, harness.server.URL+"/v1/taxonomy/topics?tenant_id="+tenant,
				harness.apiKey, nil, http.StatusOK, &current)
			require.Equal(t, int64(1), current.Revision)
			require.Len(t, current.Root.Children, 1)
			require.Equal(t, tree.subtopicID, current.Root.Children[0].Children[0].ID)
		})
	}
}
