package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	apiresponse "github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestCuratedTreeRemovalPreservesMeaningMergedOutsideFormerParent(t *testing.T) {
	for _, mode := range []string{"merge_only_control", "new_parent_removal", "legacy_parent_removal", "adopted_old_parent_removal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			harness := setupTaxonomyAPIServer(t)
			tenantID := uniqueDirectoryTaxonomyScope("curated-external-merge").TenantID
			cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
			live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Former parent", "Surviving meaning")
			activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
			recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
				TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
			})
			addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)

			var destination, merged, removed, added models.TaxonomyTopicMutationResponse
			requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
				map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
					"parent_id": live.rootID, "label": "External destination", "mutation_id": uuid.New(),
				}, http.StatusCreated, &destination)
			requestTaxonomyJSON(ctx, t, http.MethodPost,
				harness.server.URL+"/v1/taxonomy/topics/"+live.subtopicID.String()+"/merge", harness.apiKey,
				map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
					"target_id": destination.Node.ID, "mutation_id": uuid.New(),
				}, http.StatusOK, &merged)
			require.Equal(t, destination.Node.ID, merged.Node.ID)
			require.Contains(t, merged.Node.MatchingSynonyms, "Surviving meaning")

			revision := 3

			switch mode {
			case "new_parent_removal":
				requestTaxonomyJSON(ctx, t, http.MethodDelete,
					harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(), harness.apiKey,
					map[string]any{
						"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3, "mutation_id": uuid.New(),
					}, http.StatusOK, &removed)

				revision = 4
			case "legacy_parent_removal":
				requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
					"/v1/taxonomy/nodes/"+live.topicID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"analyst"}}),
					harness.apiKey, nil, http.StatusOK, nil)

				revision = 4
			case "adopted_old_parent_removal":
				transaction, err := harness.db.Begin(ctx)
				require.NoError(t, err)

				defer func() { _ = transaction.Rollback(ctx) }()

				_, err = transaction.Exec(ctx, `UPDATE taxonomy_nodes SET removed_at=NOW(),removed_by='legacy-actor'
                    WHERE id=$1 AND run_id=$2`, live.topicID, live.runID)
				require.NoError(t, err)
				_, err = transaction.Exec(ctx, `UPDATE taxonomy_runs SET curation_revision=curation_revision+1 WHERE id=$1`, live.runID)
				require.NoError(t, err)
				_, err = transaction.Exec(ctx, `INSERT INTO taxonomy_node_events
                    (tenant_id,scope_type,source_type,source_id,field_id,run_id,node_id,event_type,actor_id,old_value,new_value)
                    SELECT tenant_id,scope_type,source_type,source_id,field_id,id,$2,'soft_remove','legacy-actor',
					'{"removed_at":null}'::jsonb,'{"removed_by":"legacy-actor"}'::jsonb FROM taxonomy_runs WHERE id=$1`,
					live.runID, live.topicID)
				require.NoError(t, err)
				require.NoError(t, transaction.Commit(ctx))

				revision = 4
			}

			var assignments models.FeedbackRecordTopicAssignmentsResponse
			requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
				"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
				harness.apiKey, nil, http.StatusOK, &assignments)
			require.Equal(t, "classified", assignments.Status)
			require.Len(t, assignments.Assignments, 1)
			require.Equal(t, live.leafID, assignments.Assignments[0].TopicID)
			requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
				map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": revision,
					"parent_id": live.rootID, "label": "Surviving meaning", "mutation_id": uuid.New(),
				}, http.StatusCreated, &added)

			if mode == "merge_only_control" {
				var renamed models.TaxonomyTopicMutationResponse
				requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(), harness.apiKey,
					map[string]any{
						"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": added.Revision,
						"mutation_id": uuid.New(), "label": "Renamed former parent",
					}, http.StatusOK, &renamed)
				requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
					map[string]any{
						"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": renamed.Revision,
						"parent_id": live.rootID, "label": "Former parent", "mutation_id": uuid.New(),
					}, http.StatusCreated, nil)
			} else {
				problem := requestTaxonomyProblem(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
					map[string]any{
						"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": added.Revision,
						"parent_id": live.rootID, "label": "Former parent", "mutation_id": uuid.New(),
					}, http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
				require.Contains(t, problem.Detail, "removed topic")
			}
		})
	}
}
