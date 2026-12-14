package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyPluralReadsLegacyAssignmentWithoutInventedEvidence(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-legacy").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)

	var result map[string]any
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments",
			url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &result)
	require.Equal(t, "classified", result["status"])
	require.Equal(t, "completed", result["processing_state"])
	assignments := result["assignments"].([]any)
	require.Len(t, assignments, 1)
	assignment := assignments[0].(map[string]any)
	require.Equal(t, live.leafID.String(), assignment["topic_id"])
	require.Equal(t, "legacy", assignment["provenance"])
	require.Empty(t, assignment["evidence"])
	require.Nil(t, assignment["matched_tree_revision"])
	require.Nil(t, assignment["context_revision"])
	require.Len(t, assignment["path"], 4)
}

func TestTaxonomyPluralCountsDistinctOriginalAnswersBeforePagination(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-counts").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var left, right models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.topicID, "label": "Delivery", "mutation_id": uuid.New(),
		}, http.StatusCreated, &left)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
			"parent_id": live.topicID, "label": "Support", "mutation_id": uuid.New(),
		}, http.StatusCreated, &right)
	scope := models.TaxonomyScope{TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback"}
	recent := insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	older := insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	_, err := harness.db.Exec(ctx, `UPDATE feedback_records SET collected_at = CASE WHEN id = $1 THEN '2026-11-01'::timestamptz
  ELSE '2026-10-01'::timestamptz END WHERE id = ANY($2) AND tenant_id = $3`, recent, []uuid.UUID{recent, older}, tenantID)
	require.NoError(t, err)

	for _, link := range []struct{ record, topic uuid.UUID }{{recent, left.Node.ID}, {recent, right.Node.ID}, {older, left.Node.ID}} {
		_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
   (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
   SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
   FROM feedback_records fr WHERE fr.id = $4 AND fr.tenant_id = $2`, live.runID, tenantID, link.topic, link.record)
		require.NoError(t, err)
	}

	var plural models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recent.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &plural)
	require.Len(t, plural.Assignments, 2)
	require.Len(t, plural.Assignments[0].Path, 2)

	var counts models.TaxonomyRecordCountsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/runs/"+live.runID.String()+"/record-counts", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &counts)

	byNode := map[uuid.UUID]int64{}
	for _, entry := range counts.Counts {
		byNode[entry.NodeID] = entry.RecordCount
	}

	require.Equal(t, int64(2), byNode[live.rootID])
	require.Equal(t, int64(2), byNode[live.topicID])
	require.Equal(t, int64(2), byNode[left.Node.ID])
	require.Equal(t, int64(1), byNode[right.Node.ID])

	var records models.TaxonomyNodeRecordsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+live.topicID.String()+"/records", url.Values{"tenant_id": {tenantID}, "limit": {"2"}}),
		harness.apiKey, nil, http.StatusOK, &records)
	require.Len(t, records.Data, 2)
	require.Equal(t, recent, records.Data[0].ID)
	require.Equal(t, older, records.Data[1].ID, "deduplicate before limiting the page")
}

func TestTaxonomyPluralDirectParentAssignmentHasCompatibleSinglePath(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-parent").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
  (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
  SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
  FROM feedback_records fr WHERE fr.id = $4 AND fr.tenant_id = $2`, live.runID, tenantID, live.topicID, recordID)
	require.NoError(t, err)

	var result models.FeedbackRecordTaxonomyResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/feedback-records/"+recordID.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &result)
	require.Equal(t, models.FeedbackRecordTaxonomyClassified, result.Status)
	require.Len(t, result.Path, 1)
	require.Equal(t, live.topicID, result.Path[0].ID)

	var (
		topicID, leafID uuid.UUID
		subtopicID      *uuid.UUID
	)
	require.NoError(t, harness.db.QueryRow(ctx, `SELECT topic_node_id,subtopic_node_id,leaf_node_id
  FROM taxonomy_current_record_topics WHERE tenant_id = $1 AND feedback_record_id = $2`, tenantID, recordID).
		Scan(&topicID, &subtopicID, &leafID))
	require.Equal(t, live.topicID, topicID)
	require.Equal(t, live.topicID, leafID)
	require.Nil(t, subtopicID)

	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_record_processing
		(run_id,tenant_id,feedback_record_id,source_hash,state)
		SELECT $1,$2::varchar(255),fr.id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),'completed'
		FROM feedback_records fr WHERE fr.id=$3 AND fr.tenant_id=$2`, live.runID, tenantID, recordID)
	require.NoError(t, err)
	requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+live.topicID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"analyst"}}),
		harness.apiKey, nil, http.StatusOK, nil)

	var removed models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &removed)
	require.Equal(t, "pending", removed.Status, "removal is not a successful no-match classification")
	require.Equal(t, "pending", *removed.ProcessingState)
	require.Empty(t, removed.Assignments)
}

func TestTaxonomyPluralPreservesStoredCompatibilityChoice(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-choice").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	earlierTopic := uuid.New()
	earlierTopic[0] = 0 // Sort before the generated UUIDv7 topics without sharing a global fixture identity.
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_nodes (id,run_id,parent_id,node_type,label,level)
  VALUES ($1,$2,$3,'branch','Additional topic',1)`, earlierTopic, live.runID, live.rootID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
  (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
  SELECT $1,$2::varchar(255),fr.id,topic,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
  FROM feedback_records fr CROSS JOIN unnest($3::uuid[]) topic WHERE fr.id = $4 AND fr.tenant_id = $2`,
		live.runID, tenantID, []uuid.UUID{earlierTopic, live.leafID}, recordID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_record_selections (run_id,tenant_id,feedback_record_id,topic_id)
  VALUES ($1,$2,$3,$4)`, live.runID, tenantID, recordID, live.leafID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `UPDATE taxonomy_runs SET assignments_adopted_at=NOW() WHERE id=$1 AND tenant_id=$2`, live.runID, tenantID)
	require.NoError(t, err)

	read := func() models.FeedbackRecordTaxonomyResponse {
		var result models.FeedbackRecordTaxonomyResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+recordID.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &result)

		return result
	}
	chosen := read()
	require.Equal(t, live.leafID, chosen.Path[len(chosen.Path)-1].ID, "keep the previous choice despite a lower stable ID")
	requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+live.topicID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"analyst"}}),
		harness.apiKey, nil, http.StatusOK, nil)

	chosen = read()
	require.Len(t, chosen.Path, 1)
	require.Equal(t, earlierTopic, chosen.Path[0].ID, "choose deterministically after the old assignment is hidden")
}

func TestTaxonomyPluralSeparatesProcessingFailuresAndExclusions(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-states").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	endpoint := taxonomyURL(harness.server.URL, "/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments",
		url.Values{"tenant_id": {tenantID}})
	read := func() models.FeedbackRecordTopicAssignmentsResponse {
		var result models.FeedbackRecordTopicAssignmentsResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &result)

		return result
	}
	require.Equal(t, "pending", read().Status)

	for _, entry := range []struct{ state, expected string }{
		{"completed", "unmatched"}, {"failed", "failed"}, {"incomplete", "incomplete"}, {"unsupported", "unsupported"},
	} {
		_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_record_processing
   (run_id,tenant_id,feedback_record_id,source_hash,state,reason)
   SELECT $1,$2::varchar(255),fr.id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),$3,'test_category'
   FROM feedback_records fr WHERE fr.id=$4 AND fr.tenant_id=$2
   ON CONFLICT (run_id,feedback_record_id) DO UPDATE SET state=EXCLUDED.state,reason=EXCLUDED.reason`,
			live.runID, tenantID, entry.state, recordID)
		require.NoError(t, err)

		result := read()
		require.Equal(t, entry.expected, result.Status)
		require.Equal(t, entry.state, *result.ProcessingState)
		require.NotNil(t, result.Reason)
		require.Equal(t, "test_category", *result.Reason)
	}

	addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)

	result := read()
	require.Equal(t, "classified", result.Status, "retained matches survive a processing failure")
	require.Equal(t, "unsupported", *result.ProcessingState)

	_, err := harness.db.Exec(ctx, `UPDATE feedback_records SET source_type='formbricks_survey',
  metadata='{"question_type":"multipleChoiceSingle","answer_origin":"canned_choice"}'::jsonb
  WHERE id=$1 AND tenant_id=$2`, recordID, tenantID)
	require.NoError(t, err)

	result = read()
	require.Equal(t, "excluded", result.Status)
	require.Empty(t, result.Assignments)

	var old models.FeedbackRecordTaxonomyResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &old)
	require.Equal(t, models.FeedbackRecordTaxonomyUnclassified, old.Status)
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {"foreign-dataset"}}),
		harness.apiKey, nil, http.StatusNotFound, nil)
	_, err = harness.db.Exec(ctx, `DELETE FROM feedback_records WHERE id=$1 AND tenant_id=$2`, recordID, tenantID)
	require.NoError(t, err)
	requestTaxonomyJSON(ctx, t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusNotFound, nil)
}

func TestTaxonomyPluralSourceHashGuardsOriginalButNotTranslationAid(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("plural-source-guard").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
  (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
  SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
  FROM feedback_records fr WHERE fr.id=$4 AND fr.tenant_id=$2`, live.runID, tenantID, live.topicID, recordID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `UPDATE taxonomy_runs SET assignments_adopted_at=NOW() WHERE id=$1 AND tenant_id=$2`, live.runID, tenantID)
	require.NoError(t, err)

	read := func() models.FeedbackRecordTopicAssignmentsResponse {
		var result models.FeedbackRecordTopicAssignmentsResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &result)

		return result
	}
	require.Equal(t, "classified", read().Status)

	_, err = harness.db.Exec(ctx, `UPDATE feedback_records SET value_text_translated='A new translation aid' WHERE id=$1 AND tenant_id=$2`,
		recordID, tenantID)
	require.NoError(t, err)
	require.Equal(t, "classified", read().Status)
	// Reconciliation can correct an input while computed work is in flight. Old evidence must not attach to that source.
	_, err = harness.db.Exec(ctx, `UPDATE feedback_records SET value_text='A corrected original answer' WHERE id=$1 AND tenant_id=$2`,
		recordID, tenantID)
	require.NoError(t, err)

	result := read()
	require.Equal(t, "pending", result.Status)
	require.Empty(t, result.Assignments)

	var legacy models.FeedbackRecordTaxonomyResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &legacy)
	require.Equal(t, models.FeedbackRecordTaxonomyUnclassified, legacy.Status)

	var counts models.TaxonomyRecordCountsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/runs/"+live.runID.String()+"/record-counts", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &counts)

	for _, count := range counts.Counts {
		require.Zero(t, count.RecordCount)
	}

	var records models.TaxonomyNodeRecordsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+live.topicID.String()+"/records", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &records)
	require.Empty(t, records.Data)
}
