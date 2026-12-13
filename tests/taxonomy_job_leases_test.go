package tests

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
)

func TestTaxonomyBatchLeaseFencesExpiredWorker(t *testing.T) {
	fixture := newClassificationJobFixture(t, "batch-lease")
	ctx := t.Context()
	first, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, first)

	_, err = fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.ErrorIs(t, err, huberrors.ErrConflict, "an unexpired lease cannot be stolen")
	_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases SET expires_at=clock_timestamp()-interval '1 second'
 WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	second, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.NotEqual(t, first.Token, second.Token)
	_, err = fixture.jobs.CheckpointClassificationBatch(ctx, *first, completedClassification(first.Request, fixture).Records)
	require.ErrorIs(t, err, huberrors.ErrConflict, "a late result cannot use the new worker's lease")
	before, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Empty(t, before.Assignments)

	finished, err := fixture.jobs.CheckpointClassificationBatch(ctx, *second, completedClassification(second.Request, fixture).Records)
	require.NoError(t, err)
	require.False(t, finished, "checkpoint and whole-history publication have separate contexts")
	finished, err = fixture.jobs.FinalizeClassificationJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	after, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, after.Assignments, 1)
}

func TestTaxonomyBatchCrashesConsumeBoundedAttempts(t *testing.T) {
	fixture := newClassificationJobFixture(t, "batch-crashes")

	ctx := t.Context()
	for range 5 {
		batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.NotNil(t, batch)

		_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases
 SET expires_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Nil(t, batch, "a sixth crashed attempt must not reach a provider")

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, int64(1), status.FailedCount)
}

func TestTaxonomyBatchExpiredLeaseCannotCheckpointWithoutTakeover(t *testing.T) {
	fixture := newClassificationJobFixture(t, "expired-batch")
	ctx := t.Context()
	batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases SET expires_at=clock_timestamp()-interval '1 second'
 WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	_, err = fixture.jobs.CheckpointClassificationBatch(ctx, *batch, completedClassification(batch.Request, fixture).Records)
	require.ErrorIs(t, err, huberrors.ErrConflict)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Empty(t, assignments.Assignments)
}
