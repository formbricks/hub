package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyFinalCheckpointDoesNotDeadlockEarlierCompletedSourceErasure(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "checkpoint-previous-erasure", 33)
	finishDiscoveryWithoutAdditions(t, fixture)
	first, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Len(t, first.Request.Records, 32)
	completed := completedClassification(first.Request, fixture)
	done, err := fixture.jobs.CheckpointClassificationBatch(t.Context(), *first, completed.Records)
	require.NoError(t, err)
	require.False(t, done)
	last, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Len(t, last.Request.Records, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	eraser, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = eraser.Rollback(context.Background()) }()

	erased := first.Request.Records[0].ID
	_, err = eraser.Exec(ctx, `SELECT id FROM feedback_records WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, fixture.tenant, erased)
	require.NoError(t, err)

	var pid int
	require.NoError(t, eraser.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))

	result := make(chan error, 1)

	go func() {
		output := completedClassification(last.Request, fixture)

		_, e := fixture.jobs.CheckpointClassificationBatch(ctx, *last, output.Records)
		if e == nil {
			_, e = fixture.jobs.FinalizeClassificationJob(ctx, fixture.tenant, fixture.job.ID)
		}

		result <- e
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1
 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid))
 AND wait_event_type='Lock')`,
			pid).Scan(&waiting)

		return readErr == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)
	// The last batch is already checkpointed. This cascade must not wait on its progress counter.
	_, err = eraser.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, erased)
	require.NoError(t, err)
	require.NoError(t, eraser.Commit(ctx))
	require.NoError(t, <-result)

	saved, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", saved.State)
	require.EqualValues(t, 32, saved.CompletedCount)
	require.EqualValues(t, 1, saved.ExcludedCount)
}
