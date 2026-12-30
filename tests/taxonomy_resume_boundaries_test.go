package tests

import (
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func pausedProcessingFixture(t *testing.T) classificationJobFixture {
	t.Helper()
	fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800})

	compute, _ := budgetComputeClient(t, 0, 0)
	for range 2 {
		_, err := newTaxonomyTestJobs(fixture.jobs, compute).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	return fixture
}

func resumeRequest(fixture classificationJobFixture) models.ResumeTaxonomyJobRequest {
	return models.ResumeTaxonomyJobRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(),
	}
}

func TestResumeAcceptsCurationRejectsChangedSnapshotsAndPreservesLastGoodContextOnFailedSync(t *testing.T) {
	for _, change := range []string{"rename", "source", "applied-context", "failed-context-delivery"} {
		t.Run(change, func(t *testing.T) {
			fixture := pausedProcessingFixture(t)
			ctx := t.Context()

			switch change {
			case "rename":
				requestTaxonomyJSON(ctx, t, http.MethodPatch, fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(),
					fixture.harness.apiKey, map[string]any{
						"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1,
						"mutation_id": uuid.New(), "label": "Changed vocabulary",
					}, http.StatusOK, nil)
			case "source":
				_, err := fixture.harness.db.Exec(ctx, `UPDATE feedback_records SET field_label='Changed question' WHERE tenant_id=$1`, fixture.tenant)
				require.NoError(t, err)
			default:
				version, status := 1, http.StatusOK
				if change == "failed-context-delivery" {
					version, status = 2, http.StatusBadRequest
				}

				requestTaxonomyJSON(ctx, t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context", fixture.harness.apiKey,
					map[string]any{
						"tenant_id": fixture.tenant, "configuration_revision": 1, "graph_id": "context", "graph_revision": 1,
						"document": map[string]any{"schemaVersion": version, "sections": []any{}},
					}, status, nil)
			}

			resumed, err := fixture.jobs.ResumeJob(ctx, fixture.job.ID, resumeRequest(fixture))
			if change == "rename" {
				// Curation is compatible: the paused job rebases onto the edited tree and resumes.
				require.NoError(t, err)
				require.Equal(t, "queued", resumed.State)
				require.EqualValues(t, 2, resumed.TreeRevision)
				require.EqualValues(t, 1, resumed.Budget.ResumeCount)

				return
			}

			if change == "failed-context-delivery" {
				require.NoError(t, err)
				require.Equal(t, "queued", resumed.State)
				require.EqualValues(t, 0, resumed.Context.ConfigurationRevision)
			} else {
				require.ErrorIs(t, err, huberrors.ErrConflict)

				job, readErr := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, readErr)
				require.Equal(t, "stale", job.State)
				require.Zero(t, job.Budget.ResumeCount)
			}
		})
	}
}

func TestResumeSerializesNewWindowsAndRejectsForeignOrChangedReceiptIdentity(t *testing.T) {
	fixture := pausedProcessingFixture(t)
	request := resumeRequest(fixture)
	foreign := request
	foreign.TenantID = "another-dataset"
	_, err := fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, foreign)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	_, err = fixture.jobs.ResumeJob(t.Context(), uuid.New(), request)
	require.ErrorIs(t, err, huberrors.ErrNotFound)

	wrongRevision := request
	wrongRevision.ExpectedRevision = 9
	_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, wrongRevision)
	require.ErrorIs(t, err, huberrors.ErrConflict)

	var wait sync.WaitGroup

	errs := make([]error, 8)
	for index := range errs {
		wait.Go(func() {
			_, errs[index] = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, request)
		})
	}

	wait.Wait()

	for _, resumeErr := range errs {
		require.NoError(t, resumeErr, "concurrent lost-response retries share one window")
	}

	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, job.Budget.ResumeCount)
	_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, resumeRequest(fixture))
	require.ErrorIs(t, err, huberrors.ErrConflict)

	request.ActorID = "another-manager"
	_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, request)
	require.ErrorIs(t, err, huberrors.ErrConflict)
}

func TestResumeReceiptCapacityRollsBackTheEntireWindowGrant(t *testing.T) {
	fixture := pausedProcessingFixture(t)
	request := resumeRequest(fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_classification_requests(tenant_id,request_id,job_id,request_hash)
 SELECT $1,gen_random_uuid(),$2,repeat('a',64) FROM generate_series(1,9999)`, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, request)
	require.Error(t, err)
	require.NotErrorIs(t, err, huberrors.ErrConflict)
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "incomplete", job.State)
	require.Zero(t, job.Budget.ResumeCount)
	require.EqualValues(t, 1, job.Budget.ComputeBatches)
}
