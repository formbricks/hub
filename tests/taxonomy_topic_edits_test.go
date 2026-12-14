package tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	apiresponse "github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestCuratedTreeAddsEmptyTopicsIdempotently(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-add").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
		"parent_id": live.rootID, "label": "Delivery", "mutation_id": uuid.New(),
	}

	var added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		input, http.StatusCreated, &added)
	require.NotNil(t, added.Node)
	require.Equal(t, "Delivery", added.Node.Label)
	require.Equal(t, 1, added.Node.Level)
	require.Nil(t, added.Node.ClusterID, "an empty manual topic needs no generated cluster")
	require.Equal(t, int64(2), added.Revision)

	var replay models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey,
		input, http.StatusCreated, &replay)
	require.Equal(t, added.Node.ID, replay.Node.ID)
	require.Equal(t, added.Revision, replay.Revision)

	input["label"] = "Different request"

	conflict := requestTaxonomyProblem(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey, input,
		http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
	require.Contains(t, conflict.Detail, "mutation ID belongs to a different curation request")

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, live.rootID, tree.TreeID)
	require.Len(t, tree.Root.Children, 2)

	var records models.TaxonomyNodeRecordsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/nodes/"+added.Node.ID.String()+"/records", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &records)
	require.NotNil(t, records.Data)
	require.Empty(t, records.Data)
}

func TestCuratedTreeAddRejectsInvalidOrStaleParents(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-add-guards").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)

	otherTenant := uniqueDirectoryTaxonomyScope("curated-add-foreign").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, otherTenant)
	foreign := seedDirectoryTree(ctx, t, harness.db, otherTenant, "directory", "Foreign", "Private")
	activateDirectoryRun(ctx, t, harness.db, otherTenant, foreign.runID)

	for _, entry := range []struct {
		name, field string
		value       any
		status      int
	}{
		{"depth", "parent_id", live.leafID, http.StatusBadRequest},
		{"foreign parent", "parent_id", foreign.rootID, http.StatusNotFound},
		{"stale", "expected_revision", 2, http.StatusConflict},
		{"duplicate sibling", "label", "product", http.StatusConflict},
		{"empty", "label", " \t ", http.StatusBadRequest},
		{"label cap", "label", strings.Repeat("a", 2049), http.StatusBadRequest},
		{"unknown definition", "definition", "User text is not a separate definition", http.StatusBadRequest},
		{"zero mutation", "mutation_id", uuid.Nil, http.StatusBadRequest},
	} {
		t.Run(entry.name, func(t *testing.T) {
			input := map[string]any{
				"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
				"parent_id": live.rootID, "label": "New topic", "mutation_id": uuid.New(),
			}
			input[entry.field] = entry.value

			response := doTaxonomyRequest(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics", harness.apiKey, input)
			defer func() { require.NoError(t, response.Body.Close()) }()

			require.Equal(t, entry.status, response.StatusCode)
		})
	}

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(1), tree.Revision)
	require.Len(t, tree.Root.Children, 1)
}

func TestCuratedTreeMovePreservesIdentityAndExistingRecordPath(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-move").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	recordID := insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	addTaxonomyMember(ctx, t, harness.db, live.runID, tenantID, live.clusterID, recordID)
	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
		"parent_id": live.rootID, "mutation_id": uuid.New(),
	}

	var moved models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/topics/"+live.subtopicID.String()+"/move",
		harness.apiKey, input, http.StatusOK, &moved)
	require.Equal(t, live.subtopicID, moved.Node.ID)
	require.Equal(t, 1, moved.Node.Level)
	require.Equal(t, int64(2), moved.Revision)

	var path models.FeedbackRecordTaxonomyResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/feedback-records/"+recordID.String()+"/taxonomy", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &path)
	require.Equal(t, models.FeedbackRecordTaxonomyClassified, path.Status)
	require.Len(t, path.Path, 3)
	require.Equal(t, live.subtopicID, path.Path[0].ID)
	require.Equal(t, live.leafID, path.Path[2].ID)
	require.Equal(t, 3, path.Path[2].Level)
	// Cube and direct BI readers consume this public view, so they must follow the same moved path.
	var topicID, subtopicID, leafID uuid.UUID
	require.NoError(t, harness.db.QueryRow(ctx, `SELECT topic_node_id, subtopic_node_id, leaf_node_id
		FROM taxonomy_current_record_topics WHERE tenant_id = $1 AND feedback_record_id = $2`, tenantID, recordID).
		Scan(&topicID, &subtopicID, &leafID))
	require.Equal(t, live.subtopicID, topicID)
	require.Equal(t, live.detailID, subtopicID)
	require.Equal(t, live.leafID, leafID)
}

func TestCuratedTreeMoveRejectsInvalidOrStaleTargets(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-move-guards").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	sibling := addTopicBranch(ctx, t, harness.db, live.runID, live.rootID, "Other", "Access")
	foreignTenant := uniqueDirectoryTaxonomyScope("curated-move-foreign").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, foreignTenant)
	foreign := seedDirectoryTree(ctx, t, harness.db, foreignTenant, "directory", "Private", "Hidden")
	activateDirectoryRun(ctx, t, harness.db, foreignTenant, foreign.runID)

	for _, entry := range []struct {
		name           string
		source, target uuid.UUID
		revision       int
		status         int
	}{
		{"cycle", live.subtopicID, live.leafID, 1, http.StatusBadRequest},
		{"self", live.leafID, live.leafID, 1, http.StatusBadRequest},
		{"whole subtree depth", live.topicID, sibling.topicID, 1, http.StatusBadRequest},
		{"duplicate sibling", live.subtopicID, sibling.topicID, 1, http.StatusConflict},
		{"foreign destination", live.leafID, foreign.rootID, 1, http.StatusNotFound},
		{"foreign source", foreign.leafID, live.rootID, 1, http.StatusNotFound},
		{"root", live.rootID, live.topicID, 1, http.StatusBadRequest},
		{"stale", live.leafID, live.rootID, 2, http.StatusConflict},
	} {
		t.Run(entry.name, func(t *testing.T) {
			response := doTaxonomyRequest(ctx, t, http.MethodPost,
				harness.server.URL+"/v1/taxonomy/topics/"+entry.source.String()+"/move", harness.apiKey,
				map[string]any{
					"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": entry.revision,
					"parent_id": entry.target, "mutation_id": uuid.New(),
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

func TestCuratedTreeMoveRetriesAndSameParentAreIdempotent(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-move-retry").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	live := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, live.runID)
	endpoint := harness.server.URL + "/v1/taxonomy/topics/" + live.subtopicID.String() + "/move"
	input := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 1,
		"parent_id": live.topicID, "mutation_id": uuid.New(),
	}

	var noop models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, input, http.StatusOK, &noop)
	require.Equal(t, int64(1), noop.Revision)

	input["parent_id"], input["mutation_id"] = live.rootID, uuid.New()

	var moved, retry models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, input, http.StatusOK, &moved)
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, input, http.StatusOK, &retry)
	require.Equal(t, int64(2), moved.Revision)
	require.Equal(t, moved, retry)

	problem := requestTaxonomyProblem(ctx, t, http.MethodPost,
		harness.server.URL+"/v1/taxonomy/topics/"+live.leafID.String()+"/move", harness.apiKey, input,
		http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
	require.Contains(t, problem.Detail, "mutation ID belongs to a different curation request")
}

func TestCuratedTreeMoveRejectsCycleInShortManualBranch(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-short-cycle").TenantID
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
		harness.server.URL+"/v1/taxonomy/topics/"+parent.Node.ID.String()+"/move", harness.apiKey,
		map[string]any{
			"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": 3,
			"parent_id": child.Node.ID, "mutation_id": uuid.New(),
		})
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusBadRequest, response.StatusCode)

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/topics",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, int64(3), tree.Revision)
	require.Len(t, tree.Root.Children, 2)
}
