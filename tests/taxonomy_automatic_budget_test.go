package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestAutomationCannotAdmitAnotherWindowUntilThePausedSnapshotChanges(t *testing.T) {
	for _, kind := range []string{"incoming", "weekly"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			fixture := newLiveClassificationFixture(t, "paused-"+kind)

			fixture.jobs = repository.NewTaxonomyJobsRepository(fixture.harness.db, models.TaxonomyProcessingLimits{
				MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800,
			})
			for range 35 {
				insertIncomingRecord(t, fixture)
			}

			setTaxonomyAutomation(t, fixture, true)
			_, err := fixture.harness.db.Exec(ctx, `UPDATE taxonomy_active_runs SET activated_at='2000-01-01' WHERE tenant_id=$1`,
				fixture.tenant)
			require.NoError(t, err)

			prepare := fixture.jobs.PrepareIncomingJob

			inventory := fixture.jobs.ListIncomingClassificationTenants
			if kind == "weekly" {
				prepare = fixture.jobs.PrepareWeeklyJob
				inventory = fixture.jobs.ListDueWeeklyClassificationTenants
			}

			job, err := prepare(ctx, fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, job)

			completedLimit := 0
			if kind == "incoming" {
				completedLimit = 1
			}

			compute, dispatched := budgetComputeClient(t, 0, completedLimit)

			processor := newTaxonomyTestJobs(fixture.jobs, compute)
			for range 2 {
				_, err = processor.ProcessBatch(ctx, fixture.tenant, job.ID)
				requireTaxonomyCheckpoint(t, err)
			}

			paused, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
			require.NoError(t, err)
			require.Equal(t, "incomplete", paused.State)

			if kind == "incoming" {
				require.EqualValues(t, 1, paused.CompletedCount)
			} else {
				require.EqualValues(t, 32, paused.DiscoveryCompletedCount)
			}

			insertIncomingRecord(t, fixture) // Later arrivals cannot grant another processing window.
			_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_changes SET created_at='2000-01-01' WHERE tenant_id=$1`,
				fixture.tenant)
			require.NoError(t, err)

			if kind == "weekly" {
				_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_weekly_schedules SET next_due_at='2000-01-01' WHERE tenant_id=$1`,
					fixture.tenant)
				require.NoError(t, err)
			}

			tenants, err := inventory(ctx)
			require.NoError(t, err)
			require.NotContains(t, tenants, fixture.tenant, "unchanged paused snapshots must not crowd out runnable datasets")
			repeated, err := prepare(ctx, fixture.tenant)
			require.NoError(t, err)
			require.Nil(t, repeated)
			require.Len(t, dispatched, 1)
			// A curator edit is compatible: the paused window is not obsolete.
			requestTaxonomyJSON(ctx, t, http.MethodPatch, fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(),
				fixture.harness.apiKey, map[string]any{
					"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1,
					"mutation_id": uuid.New(), "label": "Changed vocabulary",
				}, http.StatusOK, nil)
			tenants, err = inventory(ctx)
			require.NoError(t, err)
			require.NotContains(t, tenants, fixture.tenant, "curation alone must not make paused work obsolete")
			// A new configuration makes the frozen work obsolete; automation may admit its new version.
			applyNewTaxonomyConfiguration(t, fixture, 1)

			tenants, err = inventory(ctx)
			require.NoError(t, err)
			require.Contains(t, tenants, fixture.tenant)
			fresh, err := prepare(ctx, fixture.tenant)
			require.NoError(t, err)
			old, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
			require.NoError(t, err)
			require.Equal(t, "stale", old.State)

			if kind == "weekly" {
				// Stale weekly work retains its bounded retry cooldown.
				require.Nil(t, fresh)

				_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_weekly_schedules SET next_due_at='2000-01-01' WHERE tenant_id=$1`,
					fixture.tenant)
				require.NoError(t, err)
				fresh, err = prepare(ctx, fixture.tenant)
				require.NoError(t, err)
			}

			require.NotNil(t, fresh)
			require.NotEqual(t, job.ID, fresh.ID)
			require.EqualValues(t, 2, fresh.TreeRevision)
		})
	}
}

func TestPausedIncomingSourceRoundTripCannotCrowdOutRunnableWork(t *testing.T) {
	ctx := t.Context()
	fixture := newLiveClassificationFixture(t, "paused-source-roundtrip")

	fixture.jobs = repository.NewTaxonomyJobsRepository(fixture.harness.db, models.TaxonomyProcessingLimits{
		MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800,
	})
	for range 35 {
		insertIncomingRecord(t, fixture)
	}

	setTaxonomyAutomation(t, fixture, true)
	job, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	compute, dispatched := budgetComputeClient(t, 0, 1)

	processor := newTaxonomyTestJobs(fixture.jobs, compute)
	for range 2 {
		_, err = processor.ProcessBatch(ctx, fixture.tenant, job.ID)
		requireTaxonomyCheckpoint(t, err)
	}

	first := <-dispatched
	tenants, err := fixture.jobs.ListIncomingClassificationTenants(ctx)
	require.NoError(t, err)
	require.NotContains(t, tenants, fixture.tenant)
	// The effective content returns to its old value, but its source version advanced twice.
	transaction, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	for _, label := range []string{"Temporary question", "Feedback"} {
		_, err = transaction.Exec(ctx, `UPDATE feedback_records SET field_label=$3 WHERE tenant_id=$1 AND id=$2`,
			fixture.tenant, first[0], label)
		require.NoError(t, err)
	}

	require.NoError(t, transaction.Commit(ctx))
	_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_changes SET created_at='2000-01-01' WHERE tenant_id=$1`,
		fixture.tenant)
	require.NoError(t, err)
	tenants, err = fixture.jobs.ListIncomingClassificationTenants(ctx)
	require.NoError(t, err)
	require.Contains(t, tenants, fixture.tenant)
	fresh, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, fresh, "an obsolete source version cannot remain a permanently listed paused job")
	require.NotEqual(t, job.ID, fresh.ID)
	old, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", old.State)
}
