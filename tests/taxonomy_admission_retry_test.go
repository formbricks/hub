package tests

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyAdmissionRetryIsDurableBoundedAndTenantScoped(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-retry")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)

	start := time.Now()
	next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
	require.NoError(t, err)
	require.WithinDuration(t, start.Add(time.Minute), next, 2*time.Second)
	// A new repository instance sees the saved cooldown rather than an in-memory timer.
	restarted := repository.NewTaxonomyJobsRepository(fixture.harness.db, models.DefaultTaxonomyProcessingLimits())
	job, err := restarted.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job)
	candidates, err := restarted.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.NotContains(t, candidates, fixture.tenant)

	for range 20 {
		next, err = restarted.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
		require.NoError(t, err)
		require.True(t, next.After(time.Now().Add(time.Minute)), "repeated failures increase retry spacing")
		require.True(t, next.Before(time.Now().Add(5*time.Minute+time.Second)), "retry spacing remains capped")
	}

	foreign := newLiveClassificationFixture(t, "admission-independent")
	setTaxonomyAutomation(t, foreign, true)
	insertIncomingRecord(t, foreign)
	other, err := foreign.jobs.PrepareIncomingJob(t.Context(), foreign.tenant)
	require.NoError(t, err)
	require.NotNil(t, other, "another dataset remains immediately admissible")
	// Advance only this durable fixture's clock; no sleeps or provider calls are needed.
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_admissions
 SET last_attempt_at=clock_timestamp()-interval '10 minutes',next_attempt_at=clock_timestamp()-interval '1 second'
 WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	candidates, err = restarted.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Contains(t, candidates, fixture.tenant)
	job, err = restarted.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job, "a repaired or retried snapshot resumes after the durable cooldown")

	var retained int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_admissions
 WHERE tenant_id=$1`, fixture.tenant).Scan(&retained))
	require.Zero(t, retained, "a successful admission clears its failure state")
}

func TestTaxonomyAdmissionRetryIsErasedWithTenantDataAndConfiguration(t *testing.T) {
	for _, configuration := range []bool{false, true} {
		t.Run(map[bool]string{false: "data", true: "configuration"}[configuration], func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "admission-erasure")
			setTaxonomyAutomation(t, fixture, true)
			insertIncomingRecord(t, fixture)
			_, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
			require.NoError(t, err)

			if configuration {
				_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM tenant_settings WHERE tenant_id=$1`, fixture.tenant)
			} else {
				_, err = repository.NewTenantDataRepository(fixture.harness.db, time.Second).PurgeFeedbackRecordsByTenant(t.Context(), fixture.tenant)
			}

			require.NoError(t, err)

			var retained int
			require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_admissions
 WHERE tenant_id=$1`, fixture.tenant).Scan(&retained))
			require.Zero(t, retained, "erasure removes derived retry state through its scoped foreign key")
		})
	}
}
