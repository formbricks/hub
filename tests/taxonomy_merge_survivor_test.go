package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyMergePreservesVisibleLegacySurvivorEvidence(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("merge-legacy-survivor")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	survivor := addTopicBranch(t.Context(), t, harness.db, tree.runID, tree.rootID, "Billing", "Invoices")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	record := insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
		TenantID:   tenant,
		SourceType: "api",
		SourceID:   "import",
		FieldID:    "feedback",
	})
	addTaxonomyMember(t.Context(), t, harness.db, tree.runID, tenant, survivor.clusterID, record)
	_, err := harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,matched_tree_revision,context_revision,
 provider,model)
 SELECT $1,$2::varchar(255),id,$3,'verified',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),
 '[{"start":0,"end":5}]'::jsonb,1,0,'test-provider','test-model'
 FROM feedback_records fr WHERE id=$4 AND tenant_id=$2`, tree.runID, tenant, tree.leafID, record)
	require.NoError(t, err)

	endpoint := taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+record.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenant}})

	var before models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &before)
	require.Len(t, before.Assignments, 2)

	var expected models.TaxonomyTopicAssignment

	for _, assignment := range before.Assignments {
		if assignment.TopicID == survivor.leafID {
			expected = assignment
		}
	}

	require.Equal(t, "legacy", expected.Provenance)
	require.Empty(t, expected.Evidence)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+tree.leafID.String()+"/merge",
		harness.apiKey,
		map[string]any{
			"tenant_id":         tenant,
			"actor_id":          "analyst",
			"expected_revision": 1,
			"mutation_id":       uuid.New(),
			"target_id":         survivor.leafID,
		}, http.StatusOK, nil)

	var merged models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &merged)
	require.Len(t, merged.Assignments, 1)
	require.Equal(t, expected, merged.Assignments[0], "merging a verified source must retain the survivor's established legacy provenance")
}
