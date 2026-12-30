package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyDiscoveryRechecksSourceTreeAndAppliedContextAfterHTTP(t *testing.T) {
	for _, change := range []string{"question", "tree-revision", "tree-content", "applied-context", "failed-context-delivery"} {
		t.Run(change, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-snapshot", 3)
			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyDiscoverRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				assert.Nil(t, input.Context.GraphID)
				assert.Zero(t, input.Context.Revision)

				switch change {
				case "question":
					_, err := fixture.harness.db.Exec(request.Context(), `UPDATE feedback_records
 SET field_label='Changed question' WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.records[0])
					assert.NoError(t, err)
				case "tree-revision":
					_, err := fixture.harness.db.Exec(request.Context(), `UPDATE taxonomy_runs
 SET curation_revision=curation_revision+1 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.tree.runID)
					assert.NoError(t, err)
				case "tree-content":
					_, err := fixture.harness.db.Exec(request.Context(), `UPDATE taxonomy_nodes SET label='Old replica rename'
 WHERE run_id=$1 AND id=$2`, fixture.tree.runID, fixture.tree.leafID)
					assert.NoError(t, err)
				case "applied-context":
					_, err := fixture.harness.repo.ApplyContext(request.Context(), models.ApplyTaxonomyContextRequest{
						TenantID: fixture.tenant, ConfigurationRevision: 1, GraphID: "new-applied-graph", GraphRevision: 1,
						Document: models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}},
					})
					assert.NoError(t, err)
				case "failed-context-delivery":
					requestTaxonomyJSON(request.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context",
						fixture.harness.apiKey, map[string]any{
							"tenant_id": fixture.tenant, "configuration_revision": 1,
							"graph_id": "unapplied-graph", "graph_revision": 1,
							"document": map[string]any{"schemaVersion": 2, "sections": []any{}},
						}, http.StatusBadRequest, nil)
				}

				assert.NoError(t, json.NewEncoder(writer).Encode(completedDiscovery(input)))
			}))
			finished, err := newTaxonomyTestJobs(fixture.jobs, client).
				ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			if change == "failed-context-delivery" || change == "tree-revision" {
				// A curator edit advances the revision; discovery rebases instead of going stale.
				require.False(t, finished)
				require.Equal(t, "running", status.State)
				require.Equal(t, "classification", status.Phase)
				require.EqualValues(t, 3, status.DiscoveryCompletedCount)
			} else {
				require.True(t, finished)
				require.Equal(t, "stale", status.State)
				require.Zero(t, status.DiscoveryCompletedCount)
			}

			for _, record := range fixture.records {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
				require.NoError(t, readErr)
				require.Empty(t, assignments.Assignments)
			}
		})
	}
}
