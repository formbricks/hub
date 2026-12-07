package tests

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
)

func contextErasureTestInput(tenant string) models.ApplyTaxonomyContextRequest {
	return models.ApplyTaxonomyContextRequest{
		TenantID: tenant, ConfigurationRevision: 1, GraphID: "context-erasure-test-graph", GraphRevision: 1,
		Document: models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}},
	}
}

func cleanupContextErasureTest(t *testing.T, harness *taxonomyTestServer, tenant string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, table := range []string{"taxonomy_context_erasure_fences", "taxonomy_applied_contexts"} {
			_, err := harness.db.Exec(ctx, "DELETE FROM "+table+" WHERE tenant_id=$1", tenant)
			require.NoError(t, err)
		}
	})
}

func TestContextErasureRollsBackWholeTenant(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "context-erasure-test-rollback")
	harness, tenant := fixture.harness, fixture.tenant
	cleanupContextErasureTest(t, harness, tenant)
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)

	input := contextErasureTestInput(tenant)
	before, err := harness.repo.ApplyContext(t.Context(), input)
	require.NoError(t, err)
	_, err = harness.db.Exec(t.Context(), `CREATE FUNCTION context_erasure_test_abort_context_delete() RETURNS trigger
    LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'context_erasure_test_expected_abort'; END $$`)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, dropErr := harness.db.Exec(ctx, `DROP TRIGGER IF EXISTS context_erasure_test_abort_context_delete ON taxonomy_applied_contexts`)
		require.NoError(t, dropErr)
		_, dropErr = harness.db.Exec(ctx, `DROP FUNCTION IF EXISTS context_erasure_test_abort_context_delete()`)
		require.NoError(t, dropErr)
	})
	_, err = harness.db.Exec(t.Context(), `CREATE TRIGGER context_erasure_test_abort_context_delete BEFORE DELETE ON taxonomy_applied_contexts
    FOR EACH ROW WHEN (OLD.tenant_id LIKE 'context-erasure-test-rollback-%') EXECUTE FUNCTION context_erasure_test_abort_context_delete()`)
	require.NoError(t, err)
	_, err = repository.NewTenantDataRepository(harness.db, time.Second).DeleteByTenant(t.Context(), tenant)
	require.ErrorContains(t, err, "context_erasure_test_expected_abort", "context deletion must be attempted inside the tenant transaction")
	after, err := harness.repo.GetAppliedContext(t.Context(), tenant)
	require.NoError(t, err)
	require.Equal(t, before, after, "failed deletion must retain its complete context")

	var sources, settings, runs, fences int
	require.NoError(t, harness.db.QueryRow(t.Context(), `SELECT
    (SELECT count(*) FROM feedback_records WHERE tenant_id=$1),
    (SELECT count(*) FROM tenant_settings WHERE tenant_id=$1),
    (SELECT count(*) FROM taxonomy_runs WHERE tenant_id=$1),
    (SELECT count(*) FROM taxonomy_context_erasure_fences WHERE tenant_id=$1)`, tenant).
		Scan(&sources, &settings, &runs, &fences))
	require.Positive(t, sources, "source deletions roll back together with context")
	require.Equal(t, 1, settings)
	require.Positive(t, runs)
	require.Zero(t, fences, "aborted deletion cannot retire a usable dataset")
	_, err = harness.db.Exec(t.Context(), `DROP TRIGGER context_erasure_test_abort_context_delete ON taxonomy_applied_contexts`)
	require.NoError(t, err)
	_, err = repository.NewTenantDataRepository(harness.db, time.Second).DeleteByTenant(t.Context(), tenant)
	require.NoError(t, err)

	input.ConfigurationRevision = 999
	_, err = harness.repo.ApplyContext(t.Context(), input)
	require.ErrorIs(t, err, huberrors.ErrConflict)
	after, err = harness.repo.GetAppliedContext(t.Context(), tenant)
	require.NoError(t, err)
	require.Nil(t, after.GraphID)
}

func TestContextDeprovisionDrainsInFlightFirstDelivery(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("context-erasure-test-drain").TenantID
	cleanupContextErasureTest(t, harness, tenant)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := harness.db.Exec(ctx, `CREATE FUNCTION context_erasure_test_pause_context_insert() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN PERFORM pg_advisory_xact_lock(hashtextextended('context_erasure_test_context_insert_pause',0)); RETURN NEW; END $$`)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()

		_, dropErr := harness.db.Exec(cleanupCtx, `DROP TRIGGER IF EXISTS context_erasure_test_pause_context_insert ON taxonomy_applied_contexts`)
		require.NoError(t, dropErr)
		_, dropErr = harness.db.Exec(cleanupCtx, `DROP FUNCTION IF EXISTS context_erasure_test_pause_context_insert()`)
		require.NoError(t, dropErr)
	})

	_, err = harness.db.Exec(ctx, `CREATE TRIGGER context_erasure_test_pause_context_insert BEFORE INSERT ON taxonomy_applied_contexts
    FOR EACH ROW WHEN (NEW.tenant_id LIKE 'context-erasure-test-drain-%') EXECUTE FUNCTION context_erasure_test_pause_context_insert()`)
	require.NoError(t, err)
	blocker, err := harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = blocker.Rollback(context.Background()) }()

	var blockerPID int
	require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
	_, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('context_erasure_test_context_insert_pause',0))`)
	require.NoError(t, err)

	delivery := make(chan error, 1)

	go func() {
		_, applyErr := harness.repo.ApplyContext(ctx, contextErasureTestInput(tenant))
		delivery <- applyErr

		close(delivery)
	}()

	defer func() {
		cancel()

		for range delivery {
		}
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
        WHERE $1=ANY(pg_blocking_pids(pid)) AND query LIKE 'INSERT INTO taxonomy_applied_contexts%')`, blockerPID).Scan(&waiting)

		return readErr == nil && waiting
	}, 2*time.Second, 10*time.Millisecond, "delivery has passed the fence and reached the actual context INSERT")

	purged := make(chan error, 1)

	go func() {
		_, purgeErr := repository.NewTenantDataRepository(harness.db, 5*time.Second).DeleteByTenant(ctx, tenant)
		purged <- purgeErr

		close(purged)
	}()

	defer func() {
		cancel()

		for range purged {
		}
	}()

	var (
		earlyPurge bool
		earlyErr   error
	)

	require.Eventually(t, func() bool {
		select {
		case earlyErr = <-purged:
			earlyPurge = true

			return true
		default:
		}

		var waiting bool

		readErr := harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks l
        WHERE l.locktype='advisory' AND NOT l.granted AND l.mode='ExclusiveLock'
        AND l.classid=((hashtextextended($1,0)>>32)&4294967295)::oid
        AND l.objid=(hashtextextended($1,0)&4294967295)::oid)`, repository.TenantWriteLockKey(tenant)).Scan(&waiting)

		return readErr == nil && waiting
	}, 2*time.Second, 10*time.Millisecond, "deprovision either drains the source writer or completes before its release")
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, <-delivery)

	if earlyPurge {
		require.NoError(t, earlyErr)
	} else {
		require.NoError(t, <-purged)
	}

	applied, err := harness.repo.GetAppliedContext(ctx, tenant)
	require.NoError(t, err)
	require.Nil(t, applied.GraphID, "an in-flight delivery that already passed the fence must never restore erased context")

	input := contextErasureTestInput(tenant)
	input.ConfigurationRevision = 1000
	_, err = harness.repo.ApplyContext(ctx, input)
	require.ErrorIs(t, err, huberrors.ErrConflict)
}

func TestClassificationCompletionContinuesStaleAndPausedWorkSafely(t *testing.T) {
	for _, scenario := range []string{"stale-source", "paused", "terminal-retry", "terminal-failed", "unknown-job"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "context-erasure-test-completion")
			setTaxonomyAutomation(t, fixture, true)
			record := insertIncomingRecord(t, fixture)
			job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, job)
			client, dispatched := observedClassificationClient(t, fixture)
			processor := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
			queue := newTaxonomyWorkerQueue(t, fixture, client)
			dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
			worker := workers.NewTaxonomyClassificationWorker(processor, dispatcher)
			workID := job.ID

			switch scenario {
			case "stale-source":
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET field_label='New source version'
                    WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
				require.NoError(t, err)
			case "paused":
				setTaxonomyAutomation(t, fixture, false)
			case "terminal-retry":
				finished, processErr := processor.ProcessBatch(t.Context(), fixture.tenant, job.ID)
				require.NoError(t, processErr)
				require.True(t, finished)
				nextDispatchedClassification(t, dispatched)
				record = insertIncomingRecord(t, fixture)
			case "terminal-failed":
				failingClient := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					writer.WriteHeader(http.StatusServiceUnavailable)
				}))

				failingProcessor := service.NewTaxonomyClassificationJobs(fixture.jobs, failingClient)
				for attempt := 1; attempt <= 5; attempt++ {
					finished, processErr := failingProcessor.ProcessBatch(t.Context(), fixture.tenant, job.ID)
					require.NoError(t, processErr)
					require.Equal(t, attempt == 5, finished)
				}

				state, stateErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
				require.NoError(t, stateErr)
				require.Equal(t, "failed", state.State)
				record = insertIncomingRecord(t, fixture)
			case "unknown-job":
				workID = uuid.New()
			}

			work := func() error {
				return worker.Work(t.Context(), &river.Job[service.TaxonomyClassificationArgs]{
					JobRow: &rivertype.JobRow{}, Args: service.TaxonomyClassificationArgs{TenantID: fixture.tenant, JobID: workID},
				})
			}

			err = work()
			if scenario == "unknown-job" {
				require.ErrorIs(t, err, huberrors.ErrNotFound)
			} else {
				require.NoError(t, err)
			}

			if scenario == "paused" || scenario == "unknown-job" {
				var scheduled int
				require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM river_job
                WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1`, fixture.tenant).Scan(&scheduled))
				require.Zero(t, scheduled, "paused and unknown work must not admit a continuation")
				require.Empty(t, dispatched)

				if scenario == "unknown-job" {
					return
				}

				setTaxonomyAutomation(t, fixture, true)
				require.NoError(t, work(), "stale completion retry admits after resume")
			}

			startTaxonomyQueue(t, queue)
			require.Eventually(t, func() bool {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)

				return readErr == nil && len(assignments.Assignments) == 1
			}, 3*time.Second, 20*time.Millisecond, "receiving dataset drains after finite terminal completion")
			input := nextDispatchedClassification(t, dispatched)
			require.Len(t, input.Records, 1)
			require.Equal(t, record, input.Records[0].ID)

			if scenario == "stale-source" {
				require.Equal(t, "New source version", input.Records[0].Question)
			}

			require.Eventually(t, func() bool {
				var active int

				readErr := fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM river_job
                WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1
                AND state IN ('available','pending','retryable','running','scheduled')`, fixture.tenant).Scan(&active)

				return readErr == nil && active == 0
			}, 3*time.Second, 20*time.Millisecond, "all continuation callbacks settle before cleanup")
			require.Empty(t, dispatched, "terminal input cannot be reclassified again")
		})
	}
}
