package tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestProcessingBudgetCompletesAtTheExactBoundaryIncludingErasedRemainingInputs(t *testing.T) {
	for _, erase := range []bool{false, true} {
		t.Run(map[bool]string{false: "exact-boundary", true: "last-pending-erasure"}[erase], func(t *testing.T) {
			limit := int64(4)
			if erase {
				limit = 3
			}

			fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: limit, MaxActiveComputeSeconds: 1800})
			compute, dispatched := budgetComputeClient(t, 0, 0)

			processor := service.NewTaxonomyClassificationJobs(fixture.jobs, compute)
			for range 3 {
				_, err := processor.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			<-dispatched // Discovery 32 originals.
			<-dispatched // Discovery remaining three.

			classified := <-dispatched
			if erase {
				_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND NOT(id=ANY($2::uuid[]))`,
					fixture.tenant, classified)
				require.NoError(t, err)
			}

			_, err := processor.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", job.State)
			require.Equal(t, limit, job.Budget.ComputeBatches)

			if erase {
				require.EqualValues(t, 32, job.CompletedCount)
				require.EqualValues(t, 3, job.ExcludedCount)
				require.Empty(t, dispatched, "empty finalization consumes no compute allowance")
			} else {
				require.EqualValues(t, 35, job.CompletedCount)
				require.Len(t, dispatched, 1)
			}
		})
	}
}

func TestProcessingBudgetPausedWorkStaysStoppedAcrossActualRiverRecoveryUntilExplicitResume(t *testing.T) {
	fixture := pausedProcessingFixture(t)
	compute, dispatched := budgetComputeClient(t, 0, 0)
	queue := newTaxonomyWorkerQueue(t, fixture, compute)
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Zero(t, inserted)
	startTaxonomyQueue(t, queue)
	resumed, err := fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, resumeRequest(fixture))
	require.NoError(t, err)
	require.Equal(t, "queued", resumed.State)
	inserted, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted)
	require.Eventually(t, func() bool {
		job, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)

		return readErr == nil && job.State == "incomplete" && job.Budget.ResumeCount == 1
	}, 10*time.Second, 20*time.Millisecond)
	// The receiving repository grants one batch, then the replacement worker stops again.
	require.Len(t, dispatched, 1)
	inserted, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Zero(t, inserted)
}

func TestProcessingBudgetInitialAndPrivateDraftKeepTheirReceivingTreeUntilResumeOrDiscard(t *testing.T) {
	for _, kind := range []string{"initial", "draft", "draft_catchup"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "budget-"+kind)

			var draftID uuid.UUID

			switch kind {
			case "draft_catchup":
				ready := newReadyStartOverFixture(t, "budget-catchup-ready")
				fixture, draftID = ready.classificationJobFixture, ready.draft.ID
			case "initial":
				fixture = newInitialGenerationFixture(t, "budget-initial")
			}

			fixture.jobs = repository.NewTaxonomyJobsRepository(fixture.harness.db,
				models.TaxonomyProcessingLimits{MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800})
			for range 35 {
				insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
					TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
				})
			}

			var err error

			switch kind {
			case "initial":
				fixture.job, _, err = fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
					TenantID: fixture.tenant, ActorID: "manager", MinimumAnswerCount: 3,
				})
			case "draft":
				var draft *models.TaxonomyDraft

				draft, err = fixture.jobs.CreateDraft(t.Context(), models.CreateTaxonomyDraftInput{
					Request: models.CreateTaxonomyDraftRequest{
						TenantID: fixture.tenant, ActorID: "manager", TreeID: fixture.tree.rootID,
						ExpectedRevision: 1, MutationID: uuid.New(),
					}, MinimumAnswerCount: 3,
				})
				require.NoError(t, err)

				draftID = draft.ID
				fixture.job, err = fixture.jobs.GetJob(t.Context(), fixture.tenant, draft.JobID)
			case "draft_catchup":
				var draft *models.TaxonomyDraft

				draft, err = fixture.jobs.ApplyDraft(t.Context(), draftID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "manager", MutationID: uuid.New(),
				})
				require.NoError(t, err)
				fixture.job, err = fixture.jobs.GetJob(t.Context(), fixture.tenant, draft.JobID)
			}

			require.NoError(t, err)

			compute, _ := budgetComputeClient(t, 0, 0)
			for range 2 {
				_, err = service.NewTaxonomyClassificationJobs(fixture.jobs, compute).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "incomplete", job.State)

			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			if kind == "initial" {
				require.ErrorIs(t, err, huberrors.ErrNotFound)
				retried, created, retryErr := fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
					TenantID: fixture.tenant, ActorID: "second-manager", MinimumAnswerCount: 3,
				})
				require.NoError(t, retryErr)
				require.False(t, created)
				require.Equal(t, job.ID, retried.ID)
				require.Equal(t, "incomplete", retried.State)
				require.Zero(t, retried.Budget.ResumeCount)
			} else {
				require.NoError(t, err)
				require.Equal(t, fixture.tree.runID, live.RunID)
				review, readErr := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, draftID)
				require.NoError(t, readErr)
				require.Contains(t, []string{"building", "applying"}, review.Draft.State)
				_, err = fixture.jobs.DiscardDraft(t.Context(), draftID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "manager", MutationID: uuid.New(),
				})
				require.NoError(t, err)
				_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, resumeRequest(fixture))
				require.ErrorIs(t, err, huberrors.ErrConflict)
			}
		})
	}
}
