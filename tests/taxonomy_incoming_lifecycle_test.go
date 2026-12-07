package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyIncomingPauseBeforeClaimMakesNoComputeCall(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-preclaim-pause")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	setTaxonomyAutomation(t, fixture, false)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	select {
	case <-dispatched:
		t.Fatal("paused automation dispatched to compute")
	default:
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
	setTaxonomyAutomation(t, fixture, true)
	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, next)
}

func TestTaxonomyIncomingErasureCannotResurrectReceiptOrAssignment(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-erasure")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
	require.NoError(t, err)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Equal(t, int64(1), status.ExcludedCount)

	select {
	case <-dispatched:
		t.Fatal("erased original reached compute")
	default:
	}

	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, next)
}

func TestTaxonomyIncomingSourceWriterAndClaimDoNotLoseNewVersion(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-lock-order")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	transaction, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = transaction.Rollback(context.WithoutCancel(ctx)) }()

	var writerPID int
	require.NoError(t, transaction.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID))
	_, err = transaction.Exec(ctx, `UPDATE feedback_records SET field_label='Committed newer question'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
	require.NoError(t, err)

	type result struct {
		job *models.TaxonomyJob
		err error
	}

	prepared := make(chan result, 1)

	go func() {
		job, prepareErr := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
		prepared <- result{job: job, err: prepareErr}
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)))`, writerPID).Scan(&waiting)

		return readErr == nil && waiting
	}, time.Second, 10*time.Millisecond, "claim must encounter the in-flight source writer")
	require.NoError(t, transaction.Commit(ctx))

	var job *models.TaxonomyJob

	select {
	case outcome := <-prepared:
		require.NoError(t, outcome.err, "source and receipt locks must not deadlock")
		job = outcome.job
	case <-ctx.Done():
		t.Fatal("source/claim lock order did not settle")
	}

	if job == nil {
		job, err = fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
		require.NoError(t, err)
	}

	require.NotNil(t, job, "the committed newer source version must survive the claim race")
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	input := nextDispatchedClassification(t, dispatched)
	require.Len(t, input.Records, 1)
	require.Equal(t, record, input.Records[0].ID)
	require.Equal(t, "Committed newer question", input.Records[0].Question)

	next, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, next)
}

func TestTaxonomyIncomingEnabledDatasetWithoutTreeIsNotAdmitted(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-no-active")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_active_runs WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job)

	foreign := uuid.NewString()
	job, err = fixture.jobs.PrepareIncomingJob(t.Context(), foreign)
	require.NoError(t, err)
	require.Nil(t, job)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	job, err = fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
}
