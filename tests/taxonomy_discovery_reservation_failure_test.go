package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestDiscoveryPartialReservationCleansOnlyCurrentBatchAndBoundsFailure(t *testing.T) {
	foreign := newClassificationJobFixtureWithRecords(t, "discovery-bounded-foreign-reservation", 3)
	reserved := uuid.MustParse("80000000-0000-4000-8000-000000000101")
	foreignClient, foreignPaths := discoveryPublicationClient(t, foreign.tenant, reserved)
	_, err := service.NewTaxonomyClassificationJobs(foreign.jobs, foreignClient).ProcessBatch(t.Context(), foreign.tenant, foreign.job.ID)
	require.NoError(t, err)
	require.Equal(t, "/v1/discover", <-foreignPaths)
	fixture := newClassificationJobFixtureWithRecords(t, "discovery-bounded-partial-reservation", 35)
	previous := uuid.New()
	low := uuid.MustParse("00000000-0000-4000-8000-000000000102")
	high := uuid.MustParse("f0000000-0000-4000-8000-000000000103")
	calls := 0
	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/discover", r.URL.Path, "a collided reservation cannot reach historical classification")

		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}

		calls++

		support := make([]models.TaxonomyDiscoverySupport, 0, 3)
		for _, record := range input.Records[:3] {
			support = append(support, models.TaxonomyDiscoverySupport{
				RecordID: record.ID, SourceHash: record.SourceHash,
				Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			})
		}

		output := completedDiscovery(input)
		if calls == 1 {
			assert.Len(t, input.Records, 32)

			output.Candidates = []models.TaxonomyDiscoveryCandidate{{ID: previous, Label: "Earlier valid private meaning", Support: support}}
		} else {
			assert.Len(t, input.Records, 3)

			output.Candidates = []models.TaxonomyDiscoveryCandidate{
				{ID: high, Label: "Transient fresh upper identity", Support: support},
				{ID: reserved, Label: "Conflicting proposed identity", Support: support},
				{ID: low, Label: "Transient fresh lower identity", Support: support},
			}
		}

		assert.NoError(t, json.NewEncoder(w).Encode(output))
	}))
	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	for attempt := 1; attempt <= 5; attempt++ {
		finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, attempt == 5, finished)

		var current, prior, foreignCount, failedReceipts int

		err = fixture.harness.db.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM taxonomy_discovery_candidates WHERE job_id=$1 AND id=ANY($3::uuid[])),
 (SELECT count(*) FROM taxonomy_discovery_candidates WHERE job_id=$1 AND id=$4 AND label='Earlier valid private meaning' AND NOT discarded),
 (SELECT count(*) FROM taxonomy_discovery_candidates WHERE job_id=$2 AND id=$5 AND label='Additional supported theme' AND NOT discarded),
 (SELECT count(*) FROM taxonomy_discovery_batches WHERE job_id=$1 AND status='failed' AND reason='invalid_output')`,
			fixture.job.ID, foreign.job.ID, []uuid.UUID{low, high, reserved}, previous, reserved).
			Scan(&current, &prior, &foreignCount, &failedReceipts)
		require.NoError(t, err)
		require.Zero(t, current, "partial identity reservations must not retain rejected private labels")
		require.Equal(t, 1, prior, "cleanup must preserve prior successful discovery batches")
		require.Equal(t, 1, foreignCount, "cleanup must never delete or reveal another tenant's reserved candidate")
		require.Equal(t, attempt, failedReceipts)
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, "discovery", status.Phase)
	require.EqualValues(t, 32, status.DiscoveryCompletedCount)
	require.EqualValues(t, 1, status.DiscoveryCandidateCount)

	var supports, foreignSupports, inputs int

	err = fixture.harness.db.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM taxonomy_discovery_support WHERE job_id=$1),
 (SELECT count(*) FROM taxonomy_discovery_support WHERE job_id=$2),
 (SELECT count(*) FROM taxonomy_discovery_inputs WHERE job_id=$1 AND state='failed' AND attempts=5)`,
		fixture.job.ID, foreign.job.ID).Scan(&supports, &foreignSupports, &inputs)
	require.NoError(t, err)
	require.Equal(t, 3, supports)
	require.Equal(t, 3, foreignSupports)
	require.Equal(t, 3, inputs)
	finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	require.Equal(t, 6, calls, "five failures terminalize remaining discovery without another provider call")
	tree, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, tree.Revision)
	require.Len(t, tree.Root.Children, 1)
}
