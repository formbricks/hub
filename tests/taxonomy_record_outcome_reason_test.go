package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestInterruptedOriginalDoesNotInheritUnsupportedPeerReason(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "mixed-original-reasons", 2)
	finishDiscoveryWithoutAdditions(t, fixture)
	failed := fixture.records[0]
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_inputs SET attempts=$4
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3`,
		fixture.tenant, fixture.job.ID, failed, models.TaxonomyJobMaxAttempts)
	require.NoError(t, err)
	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input models.TaxonomyClassifyRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)

			return
		}

		output := completedClassification(input, fixture)
		reason := "per_answer_processing_disabled"

		for i := range output.Records {
			output.Records[i].Status = models.TaxonomyClassifyUnsupported
			output.Records[i].Reason = &reason
			output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{}
			output.Records[i].ChunksCompleted = nil
			output.Records[i].ChunksTotal = nil
		}

		assert.NoError(t, json.NewEncoder(w).Encode(output))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "unsupported", job.State)
	original, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), failed, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, "failed", original.Status)
	require.NotNil(t, original.Reason)
	require.Equal(t, "classification_failed", *original.Reason)
	peer, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.records[1], fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, peer.Reason)
	require.Equal(t, "per_answer_processing_disabled", *peer.Reason)
}
