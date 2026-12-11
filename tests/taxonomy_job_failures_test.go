package tests

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

type classificationJobFixture struct {
	harness *taxonomyTestServer
	jobs    *repository.TaxonomyJobsRepository
	job     *models.TaxonomyJob
	tree    directoryTree
	record  uuid.UUID
	records []uuid.UUID
	tenant  string
}

func newClassificationJobFixture(t *testing.T, name string) classificationJobFixture {
	t.Helper()

	return newClassificationJobFixtureWithRecords(t, name, 1)
}

func newLiveClassificationFixture(t *testing.T, name string, options ...taxonomyAPIServerOption) classificationJobFixture {
	t.Helper()
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t, options...)
	tenant := uniqueDirectoryTaxonomyScope(name).TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	return classificationJobFixture{
		harness: harness, jobs: repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits()),
		tree: tree, tenant: tenant,
	}
}

func newClassificationJobFixtureWithRecords(t *testing.T, name string, count int) classificationJobFixture {
	t.Helper()
	fixture := newLiveClassificationFixture(t, name)
	ctx := t.Context()
	harness, tenant, tree := fixture.harness, fixture.tenant, fixture.tree

	records := make([]uuid.UUID, 0, count)
	for range count {
		records = append(records, insertScopeFeedbackRecord(ctx, t, harness.db, models.TaxonomyScope{
			TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		}))
	}

	record := records[0]
	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, err := jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: tree.rootID,
	})
	require.NoError(t, err)

	return classificationJobFixture{harness: harness, jobs: jobs, job: job, tree: tree, record: record, records: records, tenant: tenant}
}

func classificationHTTPClient(t *testing.T, handler http.Handler) *service.TaxonomyClient {
	t.Helper()

	compute := httptest.NewServer(handler)
	t.Cleanup(compute.Close)
	client, err := service.NewTaxonomyClient(service.TaxonomyClientConfig{
		ServiceURL: compute.URL, ServiceToken: "compute-test-token",
	}, compute.Client())
	require.NoError(t, err)

	return client
}

func TestTaxonomyRefreshUnavailableIsBoundedAndNeverUnmatched(t *testing.T) {
	fixture := newClassificationJobFixture(t, "provider-failure")

	_, err := fixture.harness.db.Exec(t.Context(),
		`UPDATE taxonomy_classification_jobs SET budget_compute_batch_limit=5
 WHERE tenant_id=$1
 AND id=$2`,
		fixture.tenant, fixture.job.ID)
	require.NoError(t, err)

	var calls atomic.Int32

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))

	worker := newTaxonomyTestJobs(fixture.jobs, client)
	for attempt := 1; attempt <= 6; attempt++ {
		finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		requireTaxonomyCheckpoint(t, err)
		require.Equal(t, attempt == 6, finished)
	}

	require.Equal(t, int32(5), calls.Load())
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "incomplete", status.State)
	require.Equal(t, "processing_budget", *status.Reason)
	require.Zero(t, status.FailedCount)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.NotEqual(t, "unmatched", assignments.Status)
	require.Empty(t, assignments.Assignments)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	require.Equal(t, int32(5), calls.Load(), "terminal jobs never call the provider again")
}
