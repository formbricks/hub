package tests

import (
	"bytes"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestCuratedTreeMergeUnionsLegacyAndDirectAssignments(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-merge").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var destination models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.rootID, "label": "Delivery", "mutation_id": uuid.New(),
		}, http.StatusCreated, &destination)
	scope := models.TaxonomyScope{TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback"}
	shared := insertScopeFeedbackRecord(ctx, t, harness.db, scope)

	sourceOnly := insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	for _, id := range []uuid.UUID{shared, sourceOnly} {
		addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, id)
	}

	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_record_selections(run_id,tenant_id,feedback_record_id,topic_id)
 SELECT $1,$2,record.id,$3 FROM unnest($4::uuid[]) record(id)`, live.runID, tenantID, live.leafID, []uuid.UUID{shared, sourceOnly})
	require.NoError(t, err)

	var selected models.FeedbackRecordTaxonomyResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+shared.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &selected)
	require.Equal(t, live.leafID, selected.Path[len(selected.Path)-1].ID, "establish the source-selected compatibility precondition")

	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
		(run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
		SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
		FROM feedback_records fr WHERE fr.id=$4 AND fr.tenant_id=$2`, live.runID, tenantID, destination.Node.ID, shared)
	require.NoError(t, err)

	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
		"target_id": destination.Node.ID, "mutation_id": uuid.New(),
	}
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + live.leafID.String() + "/merge"

	var merged, retried models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, input, http.StatusOK, &merged)
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, input, http.StatusOK, &retried)
	require.Equal(t, destination.Node.ID, merged.Node.ID)
	require.Equal(t, int64(3), merged.Revision)
	require.Equal(t, merged, retried)

	for _, id := range []uuid.UUID{shared, sourceOnly} {
		var assignments models.FeedbackRecordTopicAssignmentsResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+id.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &assignments)
		require.Len(t, assignments.Assignments, 1)
		require.Equal(t, destination.Node.ID, assignments.Assignments[0].TopicID)
		require.Equal(t, "legacy", assignments.Assignments[0].Provenance)
		require.Empty(t, assignments.Assignments[0].Evidence)

		var singular models.FeedbackRecordTaxonomyResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+id.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &singular)
		require.Len(t, singular.Path, 1)
		require.Equal(t, destination.Node.ID, singular.Path[0].ID)
	}

	var finalDestination models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"parent_id": live.rootID, "label": "Fulfilment", "mutation_id": uuid.New(),
		}, http.StatusCreated, &finalDestination)

	// A new, lower-ID secondary match must not replace the retained compatibility selection.
	competitor := finalDestination.Node.ID
	for index := len(competitor) - 1; index >= 0; index-- {
		if competitor[index] > 0 {
			competitor[index]--

			break
		}

		competitor[index] = 255
	}

	require.NotEqual(t, uuid.Nil, competitor)
	require.Negative(t, bytes.Compare(competitor[:], finalDestination.Node.ID[:]))
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_nodes(id,run_id,parent_id,node_type,label,level)
		VALUES ($1,$2,$3,'branch','Secondary intent',1)`, competitor, live.runID, live.rootID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
		(run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
		SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
		FROM feedback_records fr WHERE fr.id=ANY($4) AND fr.tenant_id=$2`, live.runID, tenantID, competitor, []uuid.UUID{shared, sourceOnly})
	require.NoError(t, err)

	var chained models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+destination.Node.ID.String()+"/merge",
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 4,
			"target_id": finalDestination.Node.ID, "mutation_id": uuid.New(),
		}, http.StatusOK, &chained)
	require.Equal(t, []string{"Access leaf", "Delivery"}, chained.Node.MatchingSynonyms)

	for _, id := range []uuid.UUID{shared, sourceOnly} {
		var plural models.FeedbackRecordTopicAssignmentsResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+id.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &plural)

		ids := make([]uuid.UUID, 0, len(plural.Assignments))
		for _, assignment := range plural.Assignments {
			ids = append(ids, assignment.TopicID)
			require.Equal(t, "legacy", assignment.Provenance)
			require.Empty(t, assignment.Evidence)
		}

		require.ElementsMatch(t, []uuid.UUID{finalDestination.Node.ID, competitor}, ids)

		var singular models.FeedbackRecordTaxonomyResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
			"/v1/feedback-records/"+id.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
			harness.apiKey, nil, http.StatusOK, &singular)
		require.Equal(t, finalDestination.Node.ID, singular.Path[0].ID)
	}
	// Persisted identity redirects are a database contract: every old ID resolves directly to the survivor.
	var redirect uuid.UUID
	require.NoError(t, harness.db.QueryRow(ctx, `SELECT target_topic_id FROM taxonomy_topic_redirects
		WHERE run_id=$1 AND tenant_id=$2 AND source_topic_id=$3`, live.runID, tenantID, live.leafID).Scan(&redirect))
	require.Equal(t, finalDestination.Node.ID, redirect)
}

func TestCuratedTreeMergePreservesChildrenAndMatchingVocabulary(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-merge-children").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var destination models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.rootID, "label": "Experience", "mutation_id": uuid.New(),
		}, http.StatusCreated, &destination)

	var existingChild uuid.UUID

	err := harness.db.QueryRow(ctx, `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,level,sort_order) VALUES($1,$2,'branch','Existing child',2,2147483647) RETURNING id`,
		live.runID, destination.Node.ID).Scan(&existingChild)
	require.NoError(t, err)
	record := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, record)

	var merged models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String()+"/merge",
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
			"target_id": destination.Node.ID, "mutation_id": uuid.New(),
		}, http.StatusOK, &merged)

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Len(t, tree.Root.Children, 1)
	survivor := tree.Root.Children[0]
	require.Equal(t, destination.Node.ID, survivor.ID)
	require.Equal(t, []string{"Product"}, survivor.MatchingSynonyms)
	require.Len(t, survivor.Children, 2)
	require.Equal(t, existingChild, survivor.Children[0].ID)
	require.Equal(t, live.subtopicID, survivor.Children[1].ID)

	var assignments models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+record.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &assignments)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, live.leafID, assignments.Assignments[0].TopicID)
	require.Len(t, assignments.Assignments[0].Path, 4)
	require.Equal(t, survivor.ID, assignments.Assignments[0].Path[0].ID)

	var renamed models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+survivor.ID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"label":       "Refund refusals",
			"mutation_id": uuid.New(),
		}, http.StatusOK, &renamed)

	var renamedTree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &renamedTree)
	require.Empty(t, renamedTree.Root.Children[0].MatchingSynonyms)
}

func TestCuratedTreeMergeRejectsInvalidOrStaleTargetsAtomically(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-merge-guards").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	sibling := addTopicBranch(ctx, t, harness.db, live.runID, live.rootID, "Other", "ACCESS")
	foreignTenant := uniqueDirectoryTaxonomyScope("curated-merge-foreign").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, foreignTenant)
	foreign := seedDirectoryTree(ctx, t, harness.db, foreignTenant, "directory", "Private", "Hidden")
	activateDirectoryRun(ctx, t, harness.db, foreignTenant, foreign.runID)

	for _, entry := range []struct {
		name           string
		source, target uuid.UUID
		revision       int
		status         int
	}{
		{"self", live.leafID, live.leafID, 1, http.StatusBadRequest},
		{"cycle", live.topicID, live.leafID, 1, http.StatusBadRequest},
		{"child depth", live.topicID, sibling.subtopicID, 1, http.StatusBadRequest},
		{"child name conflict", live.topicID, sibling.topicID, 1, http.StatusConflict},
		{"foreign source", foreign.leafID, live.leafID, 1, http.StatusNotFound},
		{"foreign target", live.leafID, foreign.leafID, 1, http.StatusNotFound},
		{"root source", live.rootID, live.leafID, 1, http.StatusBadRequest},
		{"root target", live.leafID, live.rootID, 1, http.StatusBadRequest},
		{"stale", live.leafID, sibling.leafID, 2, http.StatusConflict},
	} {
		t.Run(entry.name, func(t *testing.T) {
			response := doTaxonomyRequest(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+entry.source.String()+"/merge",
				harness.apiKey, map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": entry.revision,
					"target_id": entry.target, "mutation_id": uuid.New(),
				})
			defer func() { require.NoError(t, response.Body.Close()) }()

			require.Equal(t, entry.status, response.StatusCode)
		})
	}

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(1), tree.Revision)
	require.Len(t, tree.Root.Children, 2)
	original := findTaxonomyNode(tree.Root, func(node models.TaxonomyNode) bool { return node.ID == live.topicID })
	require.NotNil(t, original)
	require.Equal(t, live.subtopicID, original.Children[0].ID)
}

func TestCuratedTreeMergeRejectsCycleInShortManualBranch(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-merge-short-cycle").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var parent, child models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.rootID, "label": "Manual", "mutation_id": uuid.New(),
		}, http.StatusCreated, &parent)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 2,
			"parent_id": parent.Node.ID, "label": "Child", "mutation_id": uuid.New(),
		}, http.StatusCreated, &child)

	response := doTaxonomyRequest(ctx, t, http.MethodPost,
		harness.server.URL+"/v1/taxonomy/topics/"+parent.Node.ID.String()+"/merge", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"target_id": child.Node.ID, "mutation_id": uuid.New(),
		})
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusBadRequest, response.StatusCode)
}

func TestCuratedTreeMergeRejectsOversizedVocabularyAtomically(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-merge-vocabulary-cap").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	target := addTopicBranch(ctx, t, harness.db, live.runID, live.rootID, "Other", "Support")
	_, err := harness.db.Exec(ctx, `UPDATE taxonomy_nodes SET matching_synonyms=ARRAY(
		SELECT 'historical '||n FROM generate_series(1,10000) n) WHERE id=$1 AND run_id=$2`, target.leafID, live.runID)
	require.NoError(t, err)

	response := doTaxonomyRequest(ctx, t, http.MethodPost,
		harness.server.URL+"/v1/taxonomy/topics/"+live.leafID.String()+"/merge", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"target_id": target.leafID, "mutation_id": uuid.New(),
		})
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusBadRequest, response.StatusCode)

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(1), tree.Revision)
	require.Len(t, tree.Root.Children, 2)
}
