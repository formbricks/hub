package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
)

func TestTaxonomyDiscoveryErasureRechecksDistinctSupportBeforePublication(t *testing.T) {
	for _, originals := range []int{3, 4} {
		t.Run(map[int]string{3: "three fall below minimum", 4: "four retain three"}[originals], func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-erasure", originals)
			topicID := uuid.New()
			client, paths := discoveryPublicationClient(t, fixture.tenant, topicID)
			worker := newTaxonomyTestJobs(fixture.jobs, client)
			finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.False(t, finished)
			require.Equal(t, "/v1/discover", <-paths)
			_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
				fixture.tenant, fixture.record)
			require.NoError(t, err)

			var (
				label     string
				discarded bool
			)
			// The private derived label has no public read API; storage erasure is checked at PostgreSQL.
			err = fixture.harness.db.QueryRow(t.Context(), `SELECT label,discarded FROM taxonomy_discovery_candidates
 WHERE job_id=$1 AND tenant_id=$2 AND id=$3`, fixture.job.ID, fixture.tenant, topicID).Scan(&label, &discarded)
			require.NoError(t, err)
			require.Equal(t, originals == 3, discarded)

			if originals == 3 {
				require.Empty(t, label, "an unsupported staged meaning must not retain its derived label")
			} else {
				require.Equal(t, "Additional supported theme", label)
			}

			finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			topics, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)

			if originals == 3 {
				require.Equal(t, "stale", status.State)
				require.EqualValues(t, 1, topics.Revision)
				require.Len(t, topics.Root.Children, 1)
				require.Empty(t, paths, "invalid discovery cannot dispatch historical classification")
			} else {
				require.Equal(t, "completed", status.State)
				require.EqualValues(t, 2, topics.Revision)
				require.Len(t, topics.Root.Children, 2)
				require.Equal(t, "/v1/classify", <-paths)
			}

			for _, record := range fixture.records {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
				if record == fixture.record {
					require.ErrorIs(t, readErr, huberrors.ErrNotFound)

					continue
				}

				require.NoError(t, readErr)

				if originals == 3 {
					require.Empty(t, assignments.Assignments)
				} else {
					require.Len(t, assignments.Assignments, 1)
					require.Equal(t, topicID, assignments.Assignments[0].TopicID)
				}
			}
		})
	}
}

func TestTaxonomyDiscoverySourceErasureDoesNotWaitOnItsBlockedPublisher(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "discovery-erasure-publisher", 3)
	topicID := uuid.New()
	client, paths := discoveryPublicationClient(t, fixture.tenant, topicID)
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-paths)
	batch, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	response, err := client.ClassifyAnswers(t.Context(), batch.Request)
	require.NoError(t, err)
	require.Equal(t, "/v1/classify", <-paths)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	eraser, err := fixture.harness.db.Begin(ctx)

	require.NoError(t, err)
	defer func() { _ = eraser.Rollback(t.Context()) }()

	_, err = eraser.Exec(ctx, `SELECT id FROM feedback_records WHERE tenant_id=$1 AND id=$2 FOR UPDATE`,
		fixture.tenant, fixture.record)
	require.NoError(t, err)

	var pid int
	require.NoError(t, eraser.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))

	type publicationResult struct {
		finished bool
		err      error
	}

	result := make(chan publicationResult, 1)

	go func() {
		published, publishErr := fixture.jobs.CheckpointClassificationBatch(ctx, *batch, response.Records)
		if publishErr == nil && !published {
			published, publishErr = fixture.jobs.FinalizeClassificationJob(ctx, fixture.tenant, fixture.job.ID)
		}

		result <- publicationResult{finished: published, err: publishErr}
	}()
	// The publisher owns the job row while blocked on the source. The erasure trigger must not
	// acquire that parent row through an UPDATE or a new foreign-key reference in the reverse order.
	require.Eventually(t, func() bool {
		var waiting bool

		readErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock')`, pid).Scan(&waiting)

		return readErr == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)

	_, err = eraser.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.record)
	require.NoError(t, err)
	require.NoError(t, eraser.Commit(ctx))

	outcome := <-result
	require.NoError(t, outcome.err)
	require.True(t, outcome.finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
	topics, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, topics.Revision)
	require.Len(t, topics.Root.Children, 1)

	for _, record := range fixture.records[1:] {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Empty(t, assignments.Assignments)
	}
}
