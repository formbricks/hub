package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyRemovalInvalidatesStoredMatchAcrossSourceCorrectionAndRestoration(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("removed-restored-source")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	unaffected := addTopicBranch(t.Context(), t, harness.db, tree.runID, tree.rootID, "Unaffected", "Unrelated meaning")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	control := seedCompletedTopicMatch(t, harness.db, tenant, tree.runID, unaffected.leafID)
	record := seedCompletedTopicMatch(t, harness.db, tenant, tree.runID, tree.leafID)

	endpoint := taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+record.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenant}})

	var before models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &before)
	require.Equal(t, "classified", before.Status)
	require.Len(t, before.Assignments, 1)
	// Imports can be corrected outside this feature. A hidden old hash must still be invalidated.
	_, err := harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='A temporary import correction'
 WHERE id=$1 AND tenant_id=$2`, record, tenant)
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodDelete, harness.server.URL+"/v1/taxonomy/topics/"+tree.topicID.String(),
		harness.apiKey,
		map[string]any{
			"tenant_id":         tenant,
			"actor_id":          "analyst",
			"expected_revision": 1,
			"mutation_id":       uuid.New(),
		}, http.StatusOK, nil)
	_, err = harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='Login was confusing'
 WHERE id=$1 AND tenant_id=$2`, record, tenant)
	require.NoError(t, err)

	var restored models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &restored)
	require.Equal(t, "pending", restored.Status, "retirement must not turn an old match into a successful unmatched result")
	require.NotNil(t, restored.ProcessingState)
	require.Equal(t, "pending", *restored.ProcessingState)
	require.Empty(t, restored.Assignments)

	var unchanged models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+control.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &unchanged)
	require.Equal(t, "classified", unchanged.Status)
	require.NotNil(t, unchanged.ProcessingState)
	require.Equal(t, "completed", *unchanged.ProcessingState, "unrelated completed receipts must remain complete")
	require.Len(t, unchanged.Assignments, 1)
	require.Equal(t, unaffected.leafID, unchanged.Assignments[0].TopicID)
}

func TestTaxonomyMergeInvalidatesHiddenStoredHashAndRetainsCurrentSurvivor(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("merged-restored-source")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)
	tree := seedDirectoryTree(t.Context(), t, harness.db, tenant, "directory", "Product", "Access")
	unaffected := addTopicBranch(t.Context(), t, harness.db, tree.runID, tree.rootID, "Unaffected", "Unrelated meaning")
	activateDirectoryRun(t.Context(), t, harness.db, tenant, tree.runID)
	control := seedCompletedTopicMatch(t, harness.db, tenant, tree.runID, unaffected.leafID)

	var destination models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id":         tenant,
			"actor_id":          "analyst",
			"expected_revision": 1,
			"mutation_id":       uuid.New(),
			"parent_id":         tree.rootID,
			"label":             "Billing",
		}, http.StatusCreated, &destination)
	record := seedCompletedTopicMatch(t, harness.db, tenant, tree.runID, tree.leafID)

	endpoint := taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+record.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenant}})

	var before models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &before)
	require.Equal(t, "classified", before.Status)
	require.Len(t, before.Assignments, 1)
	// Imports can be corrected outside this feature. A hidden old hash must still be invalidated.
	_, err := harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='A temporary import correction'
 WHERE id=$1 AND tenant_id=$2`, record, tenant)
	require.NoError(t, err)
	_, err = harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1,$2::varchar(255),id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE id=$4 AND tenant_id=$2`, tree.runID, tenant, destination.Node.ID, record)
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+tree.leafID.String()+"/merge",
		harness.apiKey,
		map[string]any{
			"tenant_id":         tenant,
			"actor_id":          "analyst",
			"expected_revision": 2,
			"mutation_id":       uuid.New(),
			"target_id":         destination.Node.ID,
		}, http.StatusOK, nil)

	var survivor models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &survivor)
	require.Len(t, survivor.Assignments, 1)
	require.Equal(t, destination.Node.ID, survivor.Assignments[0].TopicID)
	require.Equal(t, "legacy", survivor.Assignments[0].Provenance)

	_, err = harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='Login was confusing'
 WHERE id=$1 AND tenant_id=$2`, record, tenant)
	require.NoError(t, err)

	var restored models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &restored)
	require.Equal(t, "pending", restored.Status, "merge must leave an invisible untransferred source hash pending")
	require.NotNil(t, restored.ProcessingState)
	require.Equal(t, "pending", *restored.ProcessingState)
	require.Empty(t, restored.Assignments)

	var unchanged models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+control.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenant}}),
		harness.apiKey, nil, http.StatusOK, &unchanged)
	require.Equal(t, "classified", unchanged.Status)
	require.NotNil(t, unchanged.ProcessingState)
	require.Equal(t, "completed", *unchanged.ProcessingState, "unrelated completed receipts must remain complete")
	require.Len(t, unchanged.Assignments, 1)
	require.Equal(t, unaffected.leafID, unchanged.Assignments[0].TopicID)
}

func seedCompletedTopicMatch(t *testing.T, db *pgxpool.Pool, tenant string, runID, topicID uuid.UUID) uuid.UUID {
	t.Helper()
	record := insertScopeFeedbackRecord(t.Context(), t, db, models.TaxonomyScope{
		TenantID:   tenant,
		SourceType: "api",
		SourceID:   "import",
		FieldID:    "feedback",
	})
	_, err := db.Exec(t.Context(), `WITH stored AS (
 INSERT INTO taxonomy_topic_assignments(run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1,$2::varchar(255),id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE id=$4 AND tenant_id=$2 RETURNING source_hash
 ) INSERT INTO taxonomy_record_processing(run_id,tenant_id,feedback_record_id,source_hash,state)
 SELECT $1,$2,$4,source_hash,'completed' FROM stored`, runID, tenant, topicID, record)
	require.NoError(t, err)

	return record
}
