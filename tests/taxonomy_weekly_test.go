package tests

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyWeeklyAdmitsOnlyDueEnabledLiveDataset(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-due")
	for range 3 {
		insertIncomingRecord(t, fixture)
	}

	ctx := t.Context()
	job, err := fixture.jobs.PrepareWeeklyJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job, "automatic discovery requires an explicit enabled setting")
	setTaxonomyAutomation(t, fixture, true)
	job, err = fixture.jobs.PrepareWeeklyJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job, "a newly published tree is not due for its first weekly update")

	_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1 AND run_id=$2`, fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	job, err = fixture.jobs.PrepareWeeklyJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job, "enabled live datasets must admit due weekly discovery without an API callback")
	require.Equal(t, "weekly", job.Kind)
	require.Equal(t, "discovery", job.Phase)
	require.EqualValues(t, 3, job.RecordCount)
	require.EqualValues(t, 3, job.DiscoveryRecordCount)
	insertIncomingRecord(t, fixture)
	repeated, err := fixture.jobs.PrepareWeeklyJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, repeated, "another scheduler cannot admit the same due interval")

	saved, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.EqualValues(t, 3, saved.RecordCount, "arrivals cannot widen the frozen history")
}

func TestTaxonomyWeeklyInvalidOldestPageDoesNotStarveNextDataset(t *testing.T) {
	db := taxonomyTestDB(t)
	prefix := seedIncomingInventoryDatasets(t, db, models.TaxonomyDispatchLimit)
	_, err := db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '9 days' WHERE left(tenant_id,length($1))=$1`, prefix)
	require.NoError(t, err)
	healthy := newLiveClassificationFixture(t, "weekly-later-healthy")
	setTaxonomyAutomation(t, healthy, true)

	for range 3 {
		insertIncomingRecord(t, healthy)
	}

	_, err = db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, healthy.tenant)
	require.NoError(t, err)
	queue := newTaxonomyQueue(t, healthy, &river.Config{})

	dispatcher := service.NewTaxonomyClassificationDispatcher(healthy.jobs, queue)
	for range 2 {
		_, err = dispatcher.Sweep(t.Context())
		require.NoError(t, err)
	}

	var incoming, weekly int
	require.NoError(t, db.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE kind='incoming'),
 count(*) FILTER(WHERE kind='weekly') FROM taxonomy_classification_jobs WHERE tenant_id=$1`, healthy.tenant).Scan(&incoming, &weekly))
	require.Equal(t, 1, incoming, "the existing admission backoff permits this healthy tenant through")
	require.Equal(t, 1, weekly, "failed due admissions must rotate out of the bounded page")
}

func TestTaxonomyWeeklySweepSchedulesAndRecoversCommittedDiscovery(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-sweep")
	setTaxonomyAutomation(t, fixture, true)

	for range 3 {
		insertIncomingRecord(t, fixture)
	}

	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	queue := newTaxonomyQueue(t, fixture, &river.Config{})
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	_, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)

	var incoming, weekly int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT
 count(*) FILTER(WHERE job.kind='incoming'), count(*) FILTER(WHERE job.kind='weekly')
 FROM river_job queued JOIN taxonomy_classification_jobs job
 ON queued.args->>'job_id'=job.id::text AND queued.args->>'tenant_id'=job.tenant_id
 WHERE job.tenant_id=$1 AND queued.kind='taxonomy_classification'`, fixture.tenant).Scan(&incoming, &weekly))
	require.Equal(t, 1, incoming, "the existing automatic queue path is a positive control")
	require.Equal(t, 1, weekly, "a periodic sweep must enqueue due discovery without a manual API request")

	for range 2 {
		_, err = dispatcher.Sweep(t.Context())
		require.NoError(t, err)
	}

	var jobID string
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT id::text FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind='weekly'`, fixture.tenant).Scan(&jobID))
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM river_job
 WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1 AND args->>'job_id'=$2`, fixture.tenant, jobID)
	require.NoError(t, err)
	_, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)

	var recovered int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM river_job
 WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1 AND args->>'job_id'=$2`, fixture.tenant, jobID).Scan(&recovered))
	require.Equal(t, 1, recovered, "a replacement scheduler recovers the exact committed weekly snapshot")
}

func TestTaxonomyWeeklyPauseBeforeClaimRecoversWhenReenabled(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-pause")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	setTaxonomyAutomation(t, fixture, false)

	var calls atomic.Int64

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	require.Zero(t, calls.Load(), "paused automatic discovery must not call a provider")
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
	require.NotNil(t, status.Reason)
	require.Equal(t, "automation_paused", *status.Reason)
	setTaxonomyAutomation(t, fixture, true)
	resumed, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, resumed, "a pause must not consume a due week without doing its work")
	require.NotEqual(t, job.ID, resumed.ID)
}

func TestTaxonomyWeeklyInventoryRechecksDuePolicyAndOpenWork(t *testing.T) {
	due := newLiveClassificationFixture(t, "weekly-inventory-due")
	recent := newLiveClassificationFixture(t, "weekly-inventory-recent")
	paused := newLiveClassificationFixture(t, "weekly-inventory-paused")
	setTaxonomyAutomation(t, due, true)
	setTaxonomyAutomation(t, recent, true)
	setTaxonomyAutomation(t, paused, false)

	for _, fixture := range []classificationJobFixture{due, paused} {
		_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant)
		require.NoError(t, err)
	}

	first, err := due.jobs.ListDueWeeklyClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Contains(t, first, due.tenant, "the sweep must recover due work from tenant metadata")
	require.NotContains(t, first, recent.tenant)
	require.NotContains(t, first, paused.tenant)
	insertIncomingRecord(t, due)
	admitted, err := due.jobs.PrepareWeeklyJob(t.Context(), due.tenant)
	require.NoError(t, err)
	require.NotNil(t, admitted)
	next, err := due.jobs.ListDueWeeklyClassificationTenants(t.Context())
	require.NoError(t, err)
	require.NotContains(t, next, due.tenant, "an admitted interval leaves the bounded inventory")
}
