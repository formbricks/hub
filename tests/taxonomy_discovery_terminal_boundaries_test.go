package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestReturnedTerminalDiscoverySettlesElapsedTimeAndErasedOriginals(t *testing.T) {
	for _, status := range []models.TaxonomyClassifyStatus{models.TaxonomyClassifyUnsupported, models.TaxonomyClassifyIncomplete} {
		t.Run(string(status), func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "terminal-discovery-accounting", 3)
			batch, err := fixture.jobs.ClaimDiscoveryBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.NotNil(t, batch)

			// A real returned admission has elapsed time, unlike abandoned lease recovery.
			_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_leases
 SET compute_admitted_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1 AND job_id=$2`,
				fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
				fixture.tenant, fixture.record)
			require.NoError(t, err)

			reason := "processing_limit"
			if status == models.TaxonomyClassifyIncomplete {
				reason = "processing_incomplete"
			}

			finished, err := fixture.jobs.CheckpointDiscoveryBatch(t.Context(), *batch, models.TaxonomyDiscoverResponse{
				TenantID: fixture.tenant, JobID: fixture.job.ID.String(), TreeID: batch.Request.TreeID,
				TreeRevision: batch.Request.TreeRevision, Status: status, Reason: &reason,
				Context:    models.TaxonomyClassifyAppliedContext{GraphID: batch.Request.Context.GraphID, Revision: batch.Request.Context.Revision},
				Candidates: []models.TaxonomyDiscoveryCandidate{}, RecordsExamined: len(batch.Request.Records),
				Provider: "synthetic", Model: "terminal-boundary", Usage: map[string]int64{},
			})
			require.NoError(t, err)
			require.True(t, finished)
			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			assert.Equal(t, string(status), job.State)
			assert.EqualValues(t, 1, job.ExcludedCount, "the full frozen roster must reconcile erased originals")
			assert.GreaterOrEqual(t, job.Budget.ActiveComputeMilliseconds, int64(1000))
			assert.Less(t, job.Budget.ActiveComputeMilliseconds, int64(10_000), "returned work must not incur the abandoned 180-second charge")
			assert.Equal(t, job.Budget.ActiveComputeMilliseconds, job.Budget.TotalActiveComputeMilliseconds)
			assert.EqualValues(t, 1, job.Budget.ComputeBatches)
		})
	}
}

func TestRefreshDoesNotCoalesceDiscardedRunningDiscovery(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "refresh-discarded-running", 3)
	client, paths := discoveryPublicationClient(t, fixture.tenant, uuid.New())
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-paths)
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
		fixture.tenant, fixture.record)
	require.NoError(t, err)

	replacement, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)
	require.NotEqual(t, fixture.job.ID, replacement.ID, "new user intent must not bind to invalidated running work")
	previous, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", previous.State)
	require.Equal(t, "queued", replacement.State)
}

func TestDiscoveryReplyReconcilesErasedSupportBeforeStaging(t *testing.T) {
	for _, originals := range []int{3, 4} {
		t.Run(map[int]string{3: "withhold below minimum", 4: "retain three survivors"}[originals], func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-reply-erasure", originals)
			topicID := uuid.New()
			client, paths := discoveryPublicationClient(t, fixture.tenant, topicID)
			batch, err := fixture.jobs.ClaimDiscoveryBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.NotNil(t, batch)
			response, err := client.DiscoverTopics(t.Context(), batch.Request)
			require.NoError(t, err)
			require.Equal(t, "/v1/discover", <-paths)
			_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
				fixture.tenant, fixture.record)
			require.NoError(t, err)

			finished, err := fixture.jobs.CheckpointDiscoveryBatch(t.Context(), *batch, *response)
			require.NoError(t, err, "erasure must not roll back useful returned work or retain its lease")
			require.False(t, finished)
			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "classification", job.Phase)

			if originals == 3 {
				require.Zero(t, job.DiscoveryCandidateCount, "unsupported derived labels must never be staged after erasure")
			} else {
				require.EqualValues(t, 1, job.DiscoveryCandidateCount)
			}

			compute, _ := budgetComputeClient(t, 0, 0)
			finished, err = service.NewTaxonomyClassificationJobs(fixture.jobs, compute).
				ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			job, err = fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", job.State)
			require.EqualValues(t, 1, job.ExcludedCount)
			topics, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Len(t, topics.Root.Children, originals-2)
		})
	}
}

func TestRefreshRechecksDiscoveryErasureAfterWaitingForSourceLocks(t *testing.T) {
	for _, state := range []string{"running", "incomplete"} {
		t.Run(state, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "refresh-review-erasure-race", 3)
			client, paths := discoveryPublicationClient(t, fixture.tenant, uuid.New())
			finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
				ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.False(t, finished)
			require.Equal(t, "/v1/discover", <-paths)

			if state == "incomplete" {
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_jobs
 SET state='incomplete',reason='processing_budget' WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			eraser, err := fixture.harness.db.Begin(ctx)

			require.NoError(t, err)
			defer func() { _ = eraser.Rollback(t.Context()) }()

			var locked bool
			require.NoError(t, eraser.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(
 hashtextextended('tenant_write|'||octet_length($1::text)||':'||$1,0))`, fixture.tenant).Scan(&locked))
			require.True(t, locked)

			var id uuid.UUID
			require.NoError(t, eraser.QueryRow(ctx, `SELECT id FROM feedback_records WHERE tenant_id=$1 AND id=$2 FOR UPDATE`,
				fixture.tenant, fixture.record).Scan(&id))

			var pid int
			require.NoError(t, eraser.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))

			type refreshResult struct {
				job *models.TaxonomyJob
				err error
			}

			refreshed := make(chan refreshResult, 1)

			go func() {
				job, refreshErr := fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
					TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
				})
				refreshed <- refreshResult{job: job, err: refreshErr}
			}()

			require.Eventually(t, func() bool {
				var waiting bool

				err := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock')`, pid).Scan(&waiting)

				return err == nil && waiting
			}, 2*time.Second, 10*time.Millisecond)

			_, err = eraser.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.record)
			require.NoError(t, err)
			require.NoError(t, eraser.Commit(ctx))

			result := <-refreshed
			require.NoError(t, result.err)
			require.NotNil(t, result.job)
			require.NotEqual(t, fixture.job.ID, result.job.ID, "metadata must be rechecked after the eraser releases its source lock")
			old, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "stale", old.State)
		})
	}
}
