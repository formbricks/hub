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

func TestCuratedTreeRemovalRetiresSubtreePreservesFeedbackAndRetries(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-remove").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_record_processing
		(run_id,tenant_id,feedback_record_id,source_hash,state)
		SELECT $1,$2::varchar(255),id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),'completed'
		FROM feedback_records fr WHERE id=$3 AND tenant_id=$2`, live.runID, tenantID, recordID)
	require.NoError(t, err)

	var before models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &before)
	require.Equal(t, "classified", before.Status)
	require.Equal(t, "completed", *before.ProcessingState)

	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1, "mutation_id": uuid.New(),
	}
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + live.topicID.String()

	var removed, retried models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodDelete, endpoint, harness.apiKey, input, http.StatusOK, &removed)
	requestTaxonomyJSON(ctx, t, http.MethodDelete, endpoint, harness.apiKey, input, http.StatusOK, &retried)
	require.Equal(t, live.topicID, removed.Node.ID)
	require.NotNil(t, removed.Node.RemovedAt)
	require.Equal(t, int64(2), removed.Revision)
	require.Equal(t, removed, retried)

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Empty(t, tree.Root.Children)

	var assignments models.FeedbackRecordTopicAssignmentsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL,
		"/v1/feedback-records/"+recordID.String()+"/taxonomy/assignments", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &assignments)
	require.Empty(t, assignments.Assignments)
	// This endpoint resolves the retained feedback record; a deleted record would return 404.
	require.Equal(t, "pending", assignments.Status)
}

func TestCuratedTreeRemovalRetainsRenamedMergedAndDescendantVocabulary(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-remove-history").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Original product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var renamed, destination, merged, removed models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(),
		harness.apiKey, map[string]any{
			"tenant_id":         tenantID,
			"actor_id":          "analyst",
			"expected_revision": 1,
			"label":             "Product",
			"mutation_id":       uuid.New(),
		},
		http.StatusOK, &renamed)
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+live.leafID.String(),
		harness.apiKey, map[string]any{
			"tenant_id":         tenantID,
			"actor_id":          "analyst",
			"expected_revision": 2,
			"label":             "Login failures",
			"mutation_id":       uuid.New(),
		},
		http.StatusOK, &renamed)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"parent_id": live.rootID, "label": "Accounts", "mutation_id": uuid.New(),
		}, http.StatusCreated, &destination)
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String()+"/merge",
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 4,
			"target_id": destination.Node.ID, "mutation_id": uuid.New(),
		}, http.StatusOK, &merged)
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+destination.Node.ID.String(),
		harness.apiKey, map[string]any{
			"tenant_id":         tenantID,
			"actor_id":          "analyst",
			"expected_revision": 5,
			"label":             "Authentication",
			"mutation_id":       uuid.New(),
		},
		http.StatusOK, &renamed)
	requestTaxonomyJSON(ctx, t, http.MethodDelete, harness.server.URL+"/v1/taxonomy/topics/"+destination.Node.ID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 6,
			"mutation_id": uuid.New(),
		}, http.StatusOK, &removed)

	for _, label := range []string{"Original product", "Product", "pRoDuCt", "Accounts", "Authentication", "Login failures", "Access leaf"} {
		requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
			map[string]any{
				"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 7,
				"parent_id": live.rootID, "label": label, "mutation_id": uuid.New(),
			}, http.StatusConflict, nil)
	}

	var different models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 7,
			"parent_id": live.rootID, "label": "Billing", "mutation_id": uuid.New(),
		}, http.StatusCreated, &different)
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+different.Node.ID.String(),
		harness.apiKey, map[string]any{
			"tenant_id":         tenantID,
			"actor_id":          "analyst",
			"expected_revision": 8,
			"label":             "Accounts",
			"mutation_id":       uuid.New(),
		},
		http.StatusConflict, nil)
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/nodes/"+different.Node.ID.String(),
		harness.apiKey, map[string]any{"tenant_id": tenantID, "actor_id": "analyst", "label": "Accounts"},
		http.StatusConflict, nil)
}

func TestCuratedTreeLegacyRemovalAlsoPreservesExclusions(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-remove-legacy").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	var removed models.TaxonomyNode
	requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+live.topicID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"legacy-actor"}}),
		harness.apiKey, nil, http.StatusOK, &removed)
	requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/nodes/"+live.leafID.String(),
		harness.apiKey, map[string]any{"tenant_id": tenantID, "actor_id": "analyst", "label": "Hidden descendant"},
		http.StatusNotFound, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &current)
	require.EqualValues(t, 2, current.Revision)
	problem := requestTaxonomyProblem(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": current.Revision,
			"parent_id": live.rootID, "label": "Product", "mutation_id": uuid.New(),
		}, http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
	require.Contains(t, problem.Detail, "removed topic")
}

func TestCuratedTreeRemovalRejectsInvalidAndForeignRequestsWithoutChangingTheTree(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-remove-guards").TenantID

	foreignTenant := uniqueDirectoryTaxonomyScope("curated-remove-foreign").TenantID
	for _, tenant := range []string{tenantID, foreignTenant} {
		cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	}

	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	foreign := seedDirectoryTree(ctx, t, harness.db, foreignTenant, "directory", "Foreign", "Other")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	activateDirectoryRun(ctx, t, harness.db, foreignTenant, foreign.runID)

	for _, invalid := range []struct {
		id       uuid.UUID
		revision int64
		status   int
	}{
		{foreign.topicID, 1, http.StatusNotFound},
		{live.topicID, 2, http.StatusConflict},
		{live.rootID, 1, http.StatusBadRequest},
		{uuid.Nil, 1, http.StatusBadRequest},
	} {
		requestTaxonomyJSON(ctx, t, http.MethodDelete, harness.server.URL+"/v1/taxonomy/topics/"+invalid.id.String(),
			harness.apiKey, map[string]any{
				"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": invalid.revision,
				"mutation_id": uuid.New(),
			}, invalid.status, nil)
	}

	requestTaxonomyJSON(ctx, t, http.MethodDelete, taxonomyURL(harness.server.URL,
		"/v1/taxonomy/nodes/"+foreign.topicID.String(), url.Values{"tenant_id": {tenantID}, "actor_id": {"legacy-actor"}}),
		harness.apiKey, nil, http.StatusNotFound, nil)

	for _, tenant := range []string{tenantID, foreignTenant} {
		var tree models.TaxonomyTopicsResponse
		requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
			url.Values{"tenant_id": {tenant}}), harness.apiKey, nil, http.StatusOK, &tree)
		require.Equal(t, int64(1), tree.Revision)
		require.Len(t, tree.Root.Children, 1)
	}
}

func TestCuratedTreeRemovalHistoryLimitRollsBackTheWholeRemoval(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-remove-limit").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	// A historical tree may already exceed today's processing budget. Its live tree stays readable.
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_exclusions(tenant_id,run_id,topic_id,label,label_hash)
		SELECT $1,$2,$3,label,encode(sha256(convert_to(label,'UTF8')),'hex')
		FROM (SELECT repeat('x',2000)||n::text AS label FROM generate_series(1,4200) n) history`, tenantID, live.runID, live.topicID)
	require.NoError(t, err)
	requestTaxonomyJSON(ctx, t, http.MethodDelete, harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(),
		harness.apiKey, map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"mutation_id": uuid.New(),
		}, http.StatusBadRequest, nil)

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(1), tree.Revision)
	require.Equal(t, live.topicID, tree.Root.Children[0].ID)
	// The failed removal must not leave a new exclusion for a retained descendant.
	var added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
			"parent_id": live.rootID, "label": "Access leaf", "mutation_id": uuid.New(),
		}, http.StatusCreated, &added)
}
