package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyTransportOutagePreservesSemanticAttemptsAndChargesCompute(t *testing.T) {
	fixture := newClassificationJobFixture(t, "transport-attempt-refund")
	finishDiscoveryWithoutAdditions(t, fixture)
	unavailable := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input models.TaxonomyClassifyRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&input))
		http.Error(w, "temporary outage", http.StatusServiceUnavailable)
	}))

	processor := newTaxonomyTestJobs(fixture.jobs, unavailable)
	for i := range 7 {
		done, err := processor.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.False(t, done)

		var retry *service.TaxonomyComputeRetryError
		require.ErrorAs(t, err, &retry)
		require.Equal(t, 30*time.Second*time.Duration(1<<min(i, 4)), retry.After)
	}

	var attempts int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(),
		`SELECT attempts FROM taxonomy_classification_inputs WHERE tenant_id=$1 AND job_id=$2`,
		fixture.tenant, fixture.job.ID).Scan(&attempts))
	require.Zero(t, attempts, "transport failures must not spend semantic attempts")
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "running", job.State)
	require.EqualValues(t, 7, job.Budget.TotalComputeBatches, "every failed transport still spends an admission")
	client, _ := observedClassificationClient(t, fixture)
	done, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, done)
}

func TestTaxonomyFifthActiveClaimIsNotAnInterruptedAttempt(t *testing.T) {
	fixture := newClassificationJobFixture(t, "fifth-live-lease")
	finishDiscoveryWithoutAdditions(t, fixture)

	for range 4 {
		batch, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		output := completedClassification(batch.Request, fixture)
		reason := "invalid_evidence"
		output.Records[0].Status = models.TaxonomyClassifyFailed
		output.Records[0].Reason = &reason
		output.Records[0].Assignments = []models.TaxonomyClassifyAssignment{}
		done, err := fixture.jobs.CheckpointClassificationBatch(t.Context(), *batch, output.Records)
		require.NoError(t, err)
		require.False(t, done)
	}

	fifth, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, fifth)
	_, err = fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.Error(t, err)

	var state string
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(),
		`SELECT state FROM taxonomy_classification_inputs WHERE tenant_id=$1 AND job_id=$2`,
		fixture.tenant, fixture.job.ID).Scan(&state))
	require.Equal(t, "pending", state, "a live fifth call must not be swept as interrupted")

	output := completedClassification(fifth.Request, fixture)
	done, err := fixture.jobs.CheckpointClassificationBatch(t.Context(), *fifth, output.Records)
	require.NoError(t, err)
	require.False(t, done)
	done, err = fixture.jobs.FinalizeClassificationJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, done)
}
