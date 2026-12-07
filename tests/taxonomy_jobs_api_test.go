package tests

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyRefreshQueuesFiniteHistoryAndPreservesPublishedLinks(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("durable-refresh").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	scope := models.TaxonomyScope{TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback"}
	record := insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	insertScopeFeedbackRecord(ctx, t, harness.db, scope)

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("Login was confusing")))
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 VALUES($1,$2,$3,$4,'legacy',$5)`, tree.runID, tenant, record, tree.topicID, hash)
	require.NoError(t, err)

	body := map[string]any{
		"tenant_id": tenant, "actor_id": "fixture-manager", "expected_revision": 1,
		"tree_id": tree.rootID.String(), "mutation_id": uuid.NewString(),
	}

	var queued models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/refresh", harness.apiKey, body, http.StatusAccepted, &queued)
	require.Equal(t, "queued", queued.State)
	require.Equal(t, int64(2), queued.RecordCount)
	appliedContext := queued.Context
	require.Nil(t, appliedContext.GraphID)
	require.Equal(t, int64(0), appliedContext.Revision)

	assignments, err := harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, tree.topicID, assignments.Assignments[0].TopicID)

	// A later arrival does not extend the already frozen Refresh, even on an identical retry.
	insertScopeFeedbackRecord(ctx, t, harness.db, scope)

	var retried models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/refresh", harness.apiKey,
		body, http.StatusAccepted, &retried)
	require.Equal(t, queued.ID, retried.ID)
	require.Equal(t, int64(2), retried.RecordCount)

	var status models.TaxonomyJob

	jobURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/jobs/"+queued.ID.String(), url.Values{"tenant_id": {tenant}})
	requestTaxonomyJSON(ctx, t, http.MethodGet, jobURL, harness.apiKey, nil, http.StatusOK, &status)
	require.Equal(t, queued.ID, status.ID)
	foreignURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/jobs/"+queued.ID.String(), url.Values{"tenant_id": {"foreign-dataset"}})
	requestTaxonomyJSON(ctx, t, http.MethodGet, foreignURL, harness.apiKey, nil, http.StatusNotFound, nil)

	// A separately coalesced request retains its receipt after the shared job becomes terminal.
	coalescedBody := map[string]any{}
	maps.Copy(coalescedBody, body)

	coalescedBody["mutation_id"] = uuid.NewString()

	var coalesced models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/refresh", harness.apiKey,
		coalescedBody, http.StatusAccepted, &coalesced)
	require.Equal(t, queued.ID, coalesced.ID)
	changed, err := harness.db.Exec(ctx, `UPDATE taxonomy_classification_jobs SET state='failed',reason='provider_unavailable'
  WHERE tenant_id=$1 AND id=$2`, tenant, queued.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), changed.RowsAffected())

	var terminalRetry models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, harness.server.URL+"/v1/taxonomy/refresh", harness.apiKey,
		coalescedBody, http.StatusAccepted, &terminalRetry)
	require.Equal(t, queued.ID, terminalRetry.ID)
	require.Equal(t, "failed", terminalRetry.State)
	require.Equal(t, int64(2), terminalRetry.RecordCount)
}

func TestTaxonomyRefreshReceiptLimitPreservesRetries(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("receipt-limit").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	body := map[string]any{
		"tenant_id": tenant, "actor_id": "fixture-manager", "expected_revision": 1,
		"tree_id": tree.rootID.String(), "mutation_id": uuid.NewString(),
	}
	endpoint := harness.server.URL + "/v1/taxonomy/refresh"

	var queued models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, body, http.StatusAccepted, &queued)
	// The original receipt plus these distinct receipts reaches the documented limit exactly.
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_classification_requests(tenant_id,request_id,job_id,request_hash)
 SELECT $1,gen_random_uuid(),$2,repeat('a',64) FROM generate_series(1,9999)`, tenant, queued.ID)
	require.NoError(t, err)

	var replay models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, body, http.StatusAccepted, &replay)
	require.Equal(t, queued.ID, replay.ID)

	body["mutation_id"] = uuid.NewString()
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, harness.apiKey, body, http.StatusBadRequest, nil)
}

func TestTaxonomyRefreshCoalescesOnlySameVocabulary(t *testing.T) {
	fixture := newClassificationJobFixture(t, "coalesce-vocabulary")
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET label='New matching meaning'
 WHERE run_id=$1 AND id=$2`, fixture.tree.runID, fixture.tree.leafID)
	require.NoError(t, err)

	body := map[string]any{
		"tenant_id": fixture.tenant, "actor_id": "fixture-manager", "expected_revision": 1,
		"tree_id": fixture.tree.rootID.String(), "mutation_id": uuid.NewString(),
	}

	var replacement models.TaxonomyJob
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/refresh",
		fixture.harness.apiKey, body, http.StatusAccepted, &replacement)
	require.NotEqual(t, fixture.job.ID, replacement.ID, "new meaning requires a fresh frozen job even after an old-replica edit")
	old, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", old.State)
}
