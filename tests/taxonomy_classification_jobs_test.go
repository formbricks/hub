package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRefreshPublishesOnlyAfterAllBatches(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("batch-publication").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	var newTopic uuid.UUID

	err = harness.db.QueryRow(ctx, `INSERT INTO taxonomy_nodes(run_id,parent_id,node_type,label,level)
 VALUES($1,$2,'leaf','Billing',1) RETURNING id`, tree.runID, tree.rootID).Scan(&newTopic)
	require.NoError(t, err)

	scope := models.TaxonomyScope{TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback"}

	var firstRecord uuid.UUID

	records := make([]uuid.UUID, 0, 33)

	for index := range 33 {
		record := insertScopeFeedbackRecord(ctx, t, harness.db, scope)

		records = append(records, record)
		if index == 0 {
			firstRecord = record
		}
	}

	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),$3::uuid,$4::uuid,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE fr.id=$3 AND fr.tenant_id=$2`, tree.runID, tenant, firstRecord, tree.topicID)
	require.NoError(t, err)

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, err := jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: tree.rootID,
	})
	require.NoError(t, err)

	compute := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "Bearer compute-test-token", request.Header.Get("Authorization"))

		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(models.TaxonomyDiscoverResponse{
				TenantID: tenant, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
				Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
				Status:  models.TaxonomyClassifyCompleted, RecordsExamined: len(input.Records),
				Candidates: []models.TaxonomyDiscoveryCandidate{}, Provider: "test-provider", Model: "test-model", Usage: map[string]int64{},
			}))

			return
		}

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.Equal(t, tenant, input.TenantID)
		output := models.TaxonomyClassifyResponse{
			TenantID: tenant, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Records: []models.TaxonomyClassifyRecordResult{},
		}

		chunks := 1
		for _, record := range input.Records {
			output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyCompleted,
				Assignments: []models.TaxonomyClassifyAssignment{{
					TopicID:  newTopic,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				}},
				Provider: "test-provider", Model: "test-model", Usage: map[string]int64{"input_tokens": 7},
				ChunksCompleted: &chunks, ChunksTotal: &chunks,
			})
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	t.Cleanup(compute.Close)
	client, err := service.NewTaxonomyClient(service.TaxonomyClientConfig{
		ServiceURL: compute.URL, ServiceToken: "compute-test-token",
	}, compute.Client())
	require.NoError(t, err)

	worker := service.NewTaxonomyClassificationJobs(jobs, client)
	finished, err := worker.ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	discoveryProgress, err := jobs.GetJob(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "discovery", discoveryProgress.Phase)
	require.EqualValues(t, 32, discoveryProgress.DiscoveryCompletedCount)
	require.Zero(t, discoveryProgress.CompletedCount)

	finished, err = worker.ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	discoveryProgress, err = jobs.GetJob(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "classification", discoveryProgress.Phase)
	require.EqualValues(t, 33, discoveryProgress.DiscoveryCompletedCount)

	finished, err = worker.ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.False(t, finished, "33 originals require more than one bounded batch")

	before, err := harness.repo.GetFeedbackRecordTopicAssignments(ctx, firstRecord, tenant)
	require.NoError(t, err)
	require.Len(t, before.Assignments, 1, "staged results must not leak into live links")

	for _, record := range records {
		current, readErr := harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, tenant)
		require.NoError(t, readErr)

		if record == firstRecord {
			require.Len(t, current.Assignments, 1)
		} else {
			require.Empty(t, current.Assignments)
		}
	}

	status, err := jobs.GetJob(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, int64(32), status.CompletedCount)
	// A new worker instance resumes from the durable checkpoint.
	finished, err = service.NewTaxonomyClassificationJobs(jobs, client).ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	after, err := harness.repo.GetFeedbackRecordTopicAssignments(ctx, firstRecord, tenant)
	require.NoError(t, err)
	require.Len(t, after.Assignments, 2, "Refresh retains old links and adds supported direct matches")
	require.Equal(t, "classified", after.Status)

	for _, record := range records {
		current, readErr := harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, tenant)
		require.NoError(t, readErr)

		if record == firstRecord {
			require.Len(t, current.Assignments, 2)
		} else {
			require.Len(t, current.Assignments, 1)
		}
	}

	status, err = jobs.GetJob(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Equal(t, int64(33), status.CompletedCount)
}

func TestTaxonomyRefreshDeduplicatesExistingLegacyMatch(t *testing.T) {
	fixture := newClassificationJobFixture(t, "legacy-adoption")
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_cluster_memberships
 (run_id,tenant_id,cluster_id,feedback_record_id) VALUES($1,$2,$3,$4)`,
		fixture.tree.runID, fixture.tenant, fixture.tree.clusterID, fixture.record)
	require.NoError(t, err)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1, "the adopted legacy link and its verified match are one direct assignment")
	require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
}
