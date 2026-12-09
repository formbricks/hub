package tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverGenerationAndApplyRecoverIntoRealRiverWorkers(t *testing.T) {
	for _, phase := range []string{"generation", "apply"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newStartOverFixture(t, "draft-river-"+phase)
			if phase == "apply" {
				for range 2 {
					_, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
						ProcessBatch(t.Context(), fixture.tenant, fixture.draft.JobID)
					require.NoError(t, err)
				}

				applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
				})
				require.NoError(t, err)

				fixture.draft = applying
			}
			// Isolate durable manual work; the independent incoming suite covers automation admission.
			setTaxonomyAutomation(t, fixture.classificationJobFixture, false)
			queue := newTaxonomyWorkerQueue(t, fixture.classificationJobFixture, fixture.client)
			dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
			count, err := dispatcher.Sweep(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, count)
			count, err = dispatcher.Sweep(t.Context())
			require.NoError(t, err)
			require.Zero(t, count)
			startTaxonomyQueue(t, queue)

			want := "ready"
			if phase == "apply" {
				want = "applied"
			}

			require.Eventually(t, func() bool {
				review, readErr := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)

				return readErr == nil && review.Draft.State == want && review.Job.State == "completed"
			}, 10*time.Second, 20*time.Millisecond)
			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)

			if phase == "generation" {
				require.Equal(t, fixture.tree.runID, live.RunID)
			} else {
				require.Equal(t, fixture.draft.RunID, live.RunID)
			}
		})
	}
}
