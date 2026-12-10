package tests

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/service"
)

func TestResumeUsesSourceRevisionIndependentlyOfIncomingAcknowledgement(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "unchanged"
		if changed {
			name = "changed_and_restored_after_acknowledgement"
		}

		t.Run(name, func(t *testing.T) {
			fixture := pausedProcessingFixture(t)
			setTaxonomyAutomation(t, fixture, true)
			compute, _ := budgetComputeClient(t, 0, 0)
			processor := service.NewTaxonomyClassificationJobs(fixture.jobs, compute)
			drain := func() {
				for range 4 {
					incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
					require.NoError(t, err)

					if incoming == nil {
						return
					}

					finished, err := processor.ProcessBatch(t.Context(), fixture.tenant, incoming.ID)
					require.NoError(t, err)
					require.True(t, finished)
				}

				t.Fatal("acknowledged versions must not be admitted again")
			}
			drain()

			var receipts int
			require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*)
 FROM taxonomy_classification_changes WHERE tenant_id=$1`, fixture.tenant).Scan(&receipts))
			require.Zero(t, receipts, "incoming publication actually deleted every pending receipt before Resume")

			if changed {
				var before, after string
				require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT md5(string_agg(
 taxonomy_classification_input_hash(fr),'' ORDER BY fr.id)) FROM feedback_records fr WHERE tenant_id=$1`,
					fixture.tenant).Scan(&before))
				_, err := fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records
 SET field_label=COALESCE(field_label,'')||' changed' WHERE tenant_id=$1`, fixture.tenant)
				require.NoError(t, err)
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records
 SET field_label=left(field_label,length(field_label)-8) WHERE tenant_id=$1`, fixture.tenant)
				require.NoError(t, err)
				require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT md5(string_agg(
 taxonomy_classification_input_hash(fr),'' ORDER BY fr.id)) FROM feedback_records fr WHERE tenant_id=$1`,
					fixture.tenant).Scan(&after))
				require.Equal(t, before, after, "the current input content is exactly restored before acknowledgement")
				drain()
			}

			resumed, err := fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, resumeRequest(fixture))
			if changed {
				require.ErrorIs(t, err, huberrors.ErrConflict, "acknowledgement cannot hide a round-trip source edit")
			} else {
				require.NoError(t, err, "acknowledging identical content must not invalidate frozen checkpoints")
				require.Equal(t, "queued", resumed.State)
				require.EqualValues(t, 1, resumed.Budget.ResumeCount)
			}
		})
	}
}
