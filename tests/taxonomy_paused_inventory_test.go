package tests

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func pausedClaimedIncoming(t *testing.T) classificationJobFixture {
	t.Helper()
	fixture := newLiveClassificationFixture(t, "paused-claimed")

	fixture.jobs = repository.NewTaxonomyJobsRepository(fixture.harness.db, models.TaxonomyProcessingLimits{
		MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800,
	})
	for range 2 {
		insertIncomingRecord(t, fixture)
	}

	setTaxonomyAutomation(t, fixture, true)

	var err error

	fixture.job, err = fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, fixture.job)
	compute, _ := budgetComputeClient(t, 0, 1)

	worker := newTaxonomyTestJobs(fixture.jobs, compute)
	for range 2 {
		_, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		requireTaxonomyCheckpoint(t, err)
	}

	paused, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "incomplete", paused.State)

	// Rehearse retained paused receipts created before terminal claim release was introduced.
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_changes SET claimed_job_id=$2
 WHERE tenant_id=$1`, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)

	var unclaimed, claimed int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE claimed_job_id IS NULL),
 count(*) FILTER(WHERE claimed_job_id=$2) FROM taxonomy_classification_changes WHERE tenant_id=$1`,
		fixture.tenant, fixture.job.ID).Scan(&unclaimed, &claimed))
	require.Zero(t, unclaimed)
	require.Positive(t, claimed)

	return fixture
}

func renamePausedVocabulary(t *testing.T, fixture classificationJobFixture) {
	t.Helper()
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(),
		fixture.harness.apiKey, map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1,
			"mutation_id": uuid.New(), "label": "Changed vocabulary",
		}, http.StatusOK, nil)
}

// obsoletePausedSnapshot changes the applied configuration, which live-tree work cannot rebase onto.
func obsoletePausedSnapshot(t *testing.T, fixture classificationJobFixture) {
	t.Helper()
	applyNewTaxonomyConfiguration(t, fixture, 1)
}

func TestObsoletePausedIncomingWithOnlyClaimedReceiptsRemainsReachable(t *testing.T) {
	fixture := pausedClaimedIncoming(t)
	tenants, err := fixture.jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.NotContains(t, tenants, fixture.tenant, "unchanged work requires explicit Resume")
	renamePausedVocabulary(t, fixture)
	tenants, err = fixture.jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.NotContains(t, tenants, fixture.tenant, "a curator edit is compatible: paused work still requires explicit Resume")
	obsoletePausedSnapshot(t, fixture)
	tenants, err = fixture.jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Contains(t, tenants, fixture.tenant, "obsolete claimed work must reach the locked review without another arrival")
	fresh, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NotEqual(t, fixture.job.ID, fresh.ID)
}

func TestPausedDiscoveryErasureRemainsReachableFromWeeklyInventory(t *testing.T) {
	for _, kind := range []string{"refresh", "weekly"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "paused-erased-"+kind)

			fixture.jobs = repository.NewTaxonomyJobsRepository(fixture.harness.db, models.TaxonomyProcessingLimits{
				MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800,
			})
			for range 3 {
				fixture.records = append(fixture.records, insertIncomingRecord(t, fixture))
			}

			setTaxonomyAutomation(t, fixture, true)
			ageWeeklyDataset(t, fixture)

			var err error
			if kind == "weekly" {
				fixture.job, err = fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
			} else {
				fixture.job, err = fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
					TenantID: fixture.tenant, ActorID: "manager", MutationID: uuid.New(), ExpectedRevision: 1, TreeID: fixture.tree.rootID,
				})
			}

			require.NoError(t, err)
			require.NotNil(t, fixture.job)
			client, _ := discoveryPublicationClient(t, fixture.tenant, uuid.New())

			worker := newTaxonomyTestJobs(fixture.jobs, client)
			for range 2 {
				_, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			paused, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "incomplete", paused.State)
			_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_weekly_schedules
 SET next_due_at='2000-01-01' WHERE tenant_id=$1`, fixture.tenant)
			require.NoError(t, err)
			tenants, err := fixture.jobs.ListDueWeeklyClassificationTenants(t.Context())
			require.NoError(t, err)
			require.NotContains(t, tenants, fixture.tenant)
			_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.records[0])
			require.NoError(t, err)
			tenants, err = fixture.jobs.ListDueWeeklyClassificationTenants(t.Context())
			require.NoError(t, err)
			require.Contains(t, tenants, fixture.tenant, "erased candidate support must invalidate the inventory snapshot too")
			_, err = fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			stale, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "stale", stale.State)
		})
	}
}

func TestStaleIncomingReplacementDoesNotInvertSourceReceiptLocks(t *testing.T) {
	fixture := pausedClaimedIncoming(t)
	obsoletePausedSnapshot(t, fixture)

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()

	source, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = source.Rollback(context.WithoutCancel(ctx)) }()

	var pid int
	require.NoError(t, source.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))

	var record uuid.UUID
	require.NoError(t, source.QueryRow(ctx, `SELECT fr.id FROM feedback_records fr JOIN taxonomy_classification_changes change
 ON change.tenant_id=fr.tenant_id AND change.feedback_record_id=fr.id WHERE fr.tenant_id=$1
 FOR UPDATE OF fr`, fixture.tenant).Scan(&record))

	prepared := make(chan error, 1)

	go func() {
		_, prepareErr := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
		prepared <- prepareErr
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)

		return readErr == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)

	_, err = source.Exec(ctx, `UPDATE feedback_records SET field_label='Corrected question'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
	require.NoError(t, err, "the source trigger must acquire its receipt without a reverse lock cycle")
	require.NoError(t, source.Commit(ctx))

	select {
	case err = <-prepared:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("replacement admission did not finish")
	}
}
