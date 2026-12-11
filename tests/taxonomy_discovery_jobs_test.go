package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRefreshFreezesDiscoveryAlongsideItsCompleteHistory(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("discovery-manifest").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	scope := models.TaxonomyScope{TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback"}
	for range 3 {
		insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	request := models.CreateTaxonomyRefreshRequest{
		TenantID: tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: tree.rootID,
	}
	job, err := jobs.CreateRefresh(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "discovery", job.Phase)
	require.Equal(t, int64(3), job.DiscoveryRecordCount)
	require.Zero(t, job.DiscoveryCompletedCount)
	require.Zero(t, job.DiscoveryCandidateCount)
	require.Equal(t, int64(3), job.RecordCount)
	// Neither later arrivals nor a request retry can widen the frozen cutoff.
	insertScopeFeedbackRecord(ctx, t, harness.db, scope)
	replayed, err := jobs.CreateRefresh(ctx, request)
	require.NoError(t, err)
	require.Equal(t, job.ID, replayed.ID)
	require.Equal(t, int64(3), replayed.DiscoveryRecordCount)
	require.Equal(t, int64(3), replayed.RecordCount)
}

func TestTaxonomyRefreshStagesDiscoveredTopicsThenPublishesTheirHistoricalAssignmentsTogether(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("discovery-publication").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenant)
	tree := seedDirectoryTree(ctx, t, harness.db, tenant, "directory", "Product", "Access")
	_, err := harness.db.Exec(ctx, `UPDATE taxonomy_nodes SET sort_order=2147483647 WHERE id=$1`, tree.topicID)
	require.NoError(t, err)
	_, err = harness.db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, tree.runID)
	require.NoError(t, err)

	scope := models.TaxonomyScope{TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback"}

	records := make([]uuid.UUID, 0, 3)
	for range 3 {
		records = append(records, insertScopeFeedbackRecord(ctx, t, harness.db, scope))
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, err := jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: tree.rootID,
	})
	require.NoError(t, err)

	newTopic := uuid.New()
	client, paths := discoveryPublicationClient(t, tenant, newTopic)
	finished, err := service.NewTaxonomyClassificationJobs(jobs, client).ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-paths)
	require.Empty(t, paths)

	before, err := harness.repo.GetTopics(ctx, tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, before.Revision)
	require.Len(t, before.Root.Children, 1, "a discovery checkpoint cannot expose additions")

	status, err := jobs.GetJob(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "classification", status.Phase)
	require.EqualValues(t, 3, status.DiscoveryCompletedCount)
	require.EqualValues(t, 1, status.DiscoveryCandidateCount)
	// A replacement worker resumes from the committed discovery checkpoint.
	finished, err = service.NewTaxonomyClassificationJobs(jobs, client).ProcessBatch(ctx, tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	after, err := harness.repo.GetTopics(ctx, tenant)
	require.NoError(t, err)
	require.EqualValues(t, 2, after.Revision)
	require.Len(t, after.Root.Children, 2)
	require.Equal(t, tree.topicID, after.Root.Children[0].ID)
	require.Equal(t, newTopic, after.Root.Children[1].ID)

	for _, record := range records {
		assignments, readErr := harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, tenant)
		require.NoError(t, readErr)
		require.Len(t, assignments.Assignments, 1)
		require.Equal(t, newTopic, assignments.Assignments[0].TopicID)
	}
}
