package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func ageWeeklyDataset(t *testing.T, fixture classificationJobFixture) {
	t.Helper()
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
}

func TestTaxonomyWeeklyConcurrentSchedulersAdmitExactlyOneSnapshot(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-concurrent")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)

	for range 3 {
		insertIncomingRecord(t, fixture)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type result struct {
		job *models.TaxonomyJob
		err error
	}

	start := make(chan struct{})
	results := make(chan result, 2)

	for range 2 {
		go func() {
			<-start

			job, err := fixture.jobs.PrepareWeeklyJob(ctx, fixture.tenant)
			results <- result{job: job, err: err}
		}()
	}

	close(start)

	admitted := 0

	for range 2 {
		select {
		case value := <-results:
			require.NoError(t, value.err)

			if value.job != nil {
				admitted++

				require.EqualValues(t, 3, value.job.RecordCount)
			}
		case <-ctx.Done():
			t.Fatal("concurrent weekly admission did not release its locks")
		}
	}

	require.Equal(t, 1, admitted)

	var persisted int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind='weekly'`, fixture.tenant).Scan(&persisted))
	require.Equal(t, 1, persisted)
}

func TestTaxonomyWeeklyLateAdmissionFailureCannotRescheduleSuccessfulWork(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-late-error")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)
	insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)

	var before, after time.Time
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT next_due_at FROM taxonomy_weekly_schedules
 WHERE tenant_id=$1`, fixture.tenant).Scan(&before))
	next, err := fixture.jobs.DeferWeeklyClassification(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.True(t, next.IsZero(), "a late failed admission must not shorten a successfully reserved week")
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT next_due_at FROM taxonomy_weekly_schedules
 WHERE tenant_id=$1`, fixture.tenant).Scan(&after))
	require.Equal(t, before, after)
}

func TestTaxonomyWeeklyRetryRemainsBoundToTheObservedTree(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-replaced-retry")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_nodes WHERE run_id=$1`, fixture.tree.runID)
	require.NoError(t, err)
	failed, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.Error(t, err)
	require.Nil(t, failed)
	next, err := fixture.jobs.DeferWeeklyClassification(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.False(t, next.IsZero(), "the actual failed snapshot is a valid backoff control")
	repeated, err := fixture.jobs.DeferWeeklyClassification(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.True(t, repeated.IsZero(), "duplicate errors cannot extend an existing cooldown")
	replacement := seedDirectoryTree(t.Context(), t, fixture.harness.db, fixture.tenant, "directory", "New product", "New access")
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs SET run_id=$2,
 activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant, replacement.runID)
	require.NoError(t, err)
	late, err := fixture.jobs.DeferWeeklyClassification(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.True(t, late.IsZero())
	admitted, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, admitted, "an old snapshot's retry cannot block its replacement")
	require.Equal(t, replacement.rootID, admitted.TreeID)
}
