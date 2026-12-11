package tests

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestLateIncomingFailureCannotDeferNewerSuccessfulAdmissionOnTheSameRun(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-generation")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_applied_contexts
 (tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash)
 VALUES($1,1,'invalid-legacy-context',1,'{"schemaVersion":2,"sections":[]}'::jsonb,repeat('0',64))`, fixture.tenant)
	require.NoError(t, err)
	_, failed := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.Error(t, failed)

	var observed *huberrors.TaxonomyAdmissionError
	require.ErrorAs(t, failed, &observed)
	require.Equal(t, fixture.tree.runID, observed.RunID)
	require.Zero(t, observed.Generation)
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)

	admitted, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, admitted)
	client, _ := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, admitted.ID)
	require.NoError(t, err)
	require.True(t, finished)
	insertIncomingRecord(t, fixture)

	next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, observed.RunID, observed.Generation)
	require.NoError(t, err)
	require.True(t, next.IsZero(), "an older failed attempt cannot install a cooldown after a newer same-run success")
	candidates, err := fixture.jobs.ListIncomingClassificationTenants(t.Context())
	require.NoError(t, err)
	require.Contains(t, candidates, fixture.tenant)
	newer, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, newer)
	require.NotEqual(t, admitted.ID, newer.ID)
	finished, err = service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, newer.ID)
	require.NoError(t, err)
	require.True(t, finished)
	insertIncomingRecord(t, fixture)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_applied_contexts
 (tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash)
 VALUES($1,1,'invalid-legacy-context',1,'{"schemaVersion":2,"sections":[]}'::jsonb,repeat('0',64))`, fixture.tenant)
	require.NoError(t, err)

	restarted := repository.NewTaxonomyJobsRepository(fixture.harness.db, models.DefaultTaxonomyProcessingLimits())
	_, failed = restarted.PrepareIncomingJob(t.Context(), fixture.tenant)

	var current *huberrors.TaxonomyAdmissionError
	require.ErrorAs(t, failed, &current)
	require.EqualValues(t, 2, current.Generation)
	next, err = restarted.DeferIncomingClassification(t.Context(), fixture.tenant, current.RunID, current.Generation)
	require.NoError(t, err)
	require.True(t, next.After(time.Now()), "a failure from the current generation must still install its bounded cooldown")
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
}
