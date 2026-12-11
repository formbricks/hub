package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func switchActiveAdmissionRun(t *testing.T, fixture classificationJobFixture) directoryTree {
	t.Helper()
	tree := seedDirectoryTree(t.Context(), t, fixture.harness.db, fixture.tenant, "directory", "Recovered", "Context")
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs SET run_id=$2
 WHERE tenant_id=$1 AND scope_type='directory'`, fixture.tenant, tree.runID)
	require.NoError(t, err)

	return tree
}

func TestTaxonomyAdmissionRetryMatchesDeclaredIntervals(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-retry-intervals")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)

	for _, spacing := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		started := time.Now()
		next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
		require.NoError(t, err)
		require.WithinDuration(t, started.Add(spacing), next, 2*time.Second)
	}
}

func TestTaxonomyAdmissionSavedOldRunCannotDelayFreshActiveRun(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-old-run")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
	require.NoError(t, err)
	replacement := switchActiveAdmissionRun(t, fixture)
	candidates, err := fixture.jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Contains(t, candidates, fixture.tenant)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, replacement.rootID, job.TreeID)
}

func TestTaxonomyAdmissionFailureForOldRunCannotDeferFreshRun(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-between-calls")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_nodes WHERE run_id=$1`, fixture.tree.runID)
	require.NoError(t, err)
	_, failed := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.Error(t, failed, "old active tree must actually fail admission")

	var snapshot *huberrors.TaxonomyAdmissionError
	require.ErrorAs(t, failed, &snapshot)
	require.Equal(t, fixture.tree.runID, snapshot.RunID)
	replacement := switchActiveAdmissionRun(t, fixture)
	// The dispatcher saves the failure after its failed Prepare transaction released the dataset lock.
	next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, snapshot.RunID, snapshot.Generation)
	require.NoError(t, err)
	require.True(t, next.IsZero(), "a replacement snapshot receives no cooldown from the failed old snapshot")
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job, "a failure observed against the old tree must not defer the unattempted fresh tree")
	require.Equal(t, replacement.rootID, job.TreeID)
}

func TestTaxonomyAdmissionPurgeKeepsOtherDatasetCooldown(t *testing.T) {
	erased := newLiveClassificationFixture(t, "admission-erased-retry")

	other := newLiveClassificationFixture(t, "admission-kept-retry")
	for _, fixture := range []classificationJobFixture{erased, other} {
		setTaxonomyAutomation(t, fixture, true)
		insertIncomingRecord(t, fixture)
		_, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
		require.NoError(t, err)
	}

	_, err := repository.NewTenantDataRepository(erased.harness.db, time.Second).PurgeFeedbackRecordsByTenant(t.Context(), erased.tenant)
	require.NoError(t, err)

	var erasedRows int
	require.NoError(t, erased.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_admissions
 WHERE tenant_id=$1`, erased.tenant).Scan(&erasedRows))
	require.Zero(t, erasedRows)
	job, err := other.jobs.PrepareIncomingJob(t.Context(), other.tenant)
	require.NoError(t, err)
	require.Nil(t, job, "erasing one dataset must not clear another dataset's durable cooldown")

	var retained int
	require.NoError(t, other.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_admissions
 WHERE tenant_id=$1`, other.tenant).Scan(&retained))
	require.Equal(t, 1, retained)
}

func TestTaxonomyAdmissionRankingOtherDispatchesOriginalText(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-ranking-original")
	setTaxonomyAutomation(t, fixture, true)

	var record uuid.UUID
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_type,value_number,tenant_id,submission_id,metadata)
 VALUES('formbricks_survey','ranking','number',2,$1,$2,
 '{"question_type":"ranking","answer_origin":"write_in","other_text":"Unclear billing"}'::jsonb) RETURNING id`,
		fixture.tenant, uuid.NewString()).Scan(&record))
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	input := nextDispatchedClassification(t, dispatched)
	require.Len(t, input.Records, 1)
	require.Equal(t, record, input.Records[0].ID)
	require.Equal(t, "Unclear billing", input.Records[0].Text)

	digest := sha256.Sum256([]byte("Unclear billing"))
	require.Equal(t, hex.EncodeToString(digest[:]), input.Records[0].SourceHash)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
}

func TestTaxonomyAdmissionLockOrderAllowsPublishingThroughRetryRace(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "snapshot-admission-locks")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)
	_, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
	require.NoError(t, err)
	replacement := switchActiveAdmissionRun(t, fixture)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	source, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = source.Rollback(context.WithoutCancel(ctx)) }()

	var sourcePID int
	require.NoError(t, source.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&sourcePID))

	var locked uuid.UUID
	require.NoError(t, source.QueryRow(ctx, `SELECT id FROM feedback_records
 WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, fixture.tenant, record).Scan(&locked))

	prepared := make(chan error, 1)

	go func() {
		job, prepareErr := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
		if prepareErr == nil && job == nil {
			prepareErr = context.Canceled
		}

		prepared <- prepareErr
	}()

	var publisherPID int

	require.Eventually(t, func() bool {
		readErr := fixture.harness.db.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)) LIMIT 1`, sourcePID).Scan(&publisherPID)

		return readErr == nil
	}, time.Second, 10*time.Millisecond, "real Prepare must hold its dataset/run while waiting on the original")

	deferred := make(chan error, 1)

	go func() {
		_, deferErr := fixture.jobs.DeferIncomingClassification(ctx, fixture.tenant, replacement.runID, 0)
		deferred <- deferErr
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)))`, publisherPID).Scan(&waiting)

		return readErr == nil && waiting
	}, time.Second, 10*time.Millisecond, "retry must encounter the in-flight real publisher")
	require.NoError(t, source.Commit(ctx))

	select {
	case prepareErr := <-prepared:
		require.NoError(t, prepareErr, "dataset/source/metadata lock order must allow publication")
	case <-ctx.Done():
		t.Fatal("publisher did not finish")
	}

	select {
	case deferErr := <-deferred:
		require.NoError(t, deferErr, "retry must not invert the publisher's run/metadata order")
	case <-ctx.Done():
		t.Fatal("retry did not finish")
	}
}
