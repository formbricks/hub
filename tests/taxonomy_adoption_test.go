package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestCuratedTreeAdoptsLegacyRemovalHistoryBeforeEveryEditPath(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	for _, example := range []struct{ operation, label string }{
		{"add", "Current product"},
		{"add", "Original product"},
		{"add", "Previous product"},
		{"add", "Access leaf"},
		{"rename", "Current product"},
		{"legacy-rename", "Current product"},
		{"hidden-rename", "Hidden child edit"},
		{"hidden-remove", ""},
		{"processing", ""},
	} {
		t.Run(example.operation+" "+example.label, func(t *testing.T) {
			ctx := t.Context()
			tenantID := uniqueDirectoryTaxonomyScope("curated-adopt-removal").TenantID
			cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
			live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Original product", "Access")
			activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

			var billing, renamed models.TaxonomyTopicMutationResponse
			requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
				map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
					"parent_id": live.rootID, "label": "Billing", "mutation_id": uuid.New(),
				}, http.StatusCreated, &billing)

			for revision, label := range []string{"Previous product", "Current product"} {
				requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(), harness.apiKey,
					map[string]any{
						"tenant_id":         tenantID,
						"actor_id":          "analyst",
						"expected_revision": revision + 2,
						"label":             label,
						"mutation_id":       uuid.New(),
					},
					http.StatusOK, &renamed)
			}

			recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
				TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
			})
			addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)
			_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_record_processing(run_id,tenant_id,feedback_record_id,source_hash,state)
				SELECT $1,$2::varchar(255),id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),'completed'
				FROM feedback_records fr WHERE id=$3 AND tenant_id=$2`, live.runID, tenantID, recordID)
			require.NoError(t, err)
			// Reproduce the previous release's removal: only the parent is retired, descendants stay.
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
				'{"removed_at":null}'::jsonb,'{"removed_by":"legacy-actor"}'::jsonb FROM taxonomy_runs WHERE id=$1`, live.runID, live.topicID)
			require.NoError(t, err)
			require.NoError(t, transaction.Commit(ctx))

			var tree models.TaxonomyTopicsResponse
			requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
				harness.apiKey, nil, http.StatusOK, &tree)
			require.Equal(t, live.rootID, tree.Root.ID)
			require.Equal(t, int64(5), tree.Revision)
			require.Len(t, tree.Root.Children, 1)

			switch example.operation {
			case "add":
				requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
					map[string]any{
						"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 5,
						"parent_id": live.rootID, "label": example.label, "mutation_id": uuid.New(),
					}, http.StatusConflict, nil)
			case "rename":
				requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+billing.Node.ID.String(), harness.apiKey,
					map[string]any{
						"tenant_id":         tenantID,
						"actor_id":          "analyst",
						"expected_revision": 5,
						"label":             example.label,
						"mutation_id":       uuid.New(),
					}, http.StatusConflict, nil)
			case "legacy-rename":
				requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/nodes/"+billing.Node.ID.String(), harness.apiKey,
					map[string]any{"tenant_id": tenantID, "actor_id": "analyst", "label": example.label}, http.StatusConflict, nil)
			case "hidden-rename", "hidden-remove", "processing":
				// This is the first successful edit after the old removal. The legacy
				// endpoint itself must commit adoption before subsequent reads and edits.
				requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/nodes/"+billing.Node.ID.String(), harness.apiKey,
					map[string]any{
						"tenant_id": tenantID,
						"actor_id":  "analyst",
						"label":     "Billing updated",
					},
					http.StatusOK, nil)

				var adopted bool

				err := harness.db.QueryRow(ctx, `SELECT exclusions_adopted_at IS NOT NULL
 FROM taxonomy_runs WHERE id=$1 AND tenant_id=$2`, live.runID, tenantID).Scan(&adopted)
				require.NoError(t, err)
				require.True(t, adopted)

				switch example.operation {
				case "processing":
					var assignments models.FeedbackRecordTopicAssignmentsResponse
					requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
						"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
						harness.apiKey, nil, http.StatusOK, &assignments)
					require.Equal(t, "pending", assignments.Status)
					require.Empty(t, assignments.Assignments)
				case "hidden-rename":
					requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/nodes/"+live.leafID.String(), harness.apiKey,
						map[string]any{"tenant_id": tenantID, "actor_id": "analyst", "label": example.label}, http.StatusNotFound, nil)
				case "hidden-remove":
					requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
						"/v1/taxonomy/nodes/"+live.leafID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"analyst"}}),
						harness.apiKey, nil, http.StatusNotFound, nil)
				}
			}
		})
	}
}

func TestCuratedTreeAdoptionDoesNotRejectMergedSourceMeaning(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-adopt-merge").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var destination, merged, added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.rootID, "label": "Experience", "mutation_id": uuid.New(),
		}, http.StatusCreated, &destination)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String()+"/merge", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
			"target_id": destination.Node.ID, "mutation_id": uuid.New(),
		}, http.StatusOK, &merged)
	// An existing merged tree starts unadopted when the new migration is applied.
	_, err := harness.db.Exec(ctx, `UPDATE taxonomy_runs SET exclusions_adopted_at=NULL WHERE id=$1`, live.runID)
	require.NoError(t, err)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"parent_id": live.rootID, "label": "Product", "mutation_id": uuid.New(),
		}, http.StatusCreated, &added)
	require.NotEqual(t, live.topicID, added.Node.ID)
}
