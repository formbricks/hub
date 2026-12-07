package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func stageTwoDiscoveryCandidates(t *testing.T, fixture classificationJobFixture) {
	t.Helper()
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/v1/discover", request.URL.Path)

		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		output := completedDiscovery(input)

		support := make([]models.TaxonomyDiscoverySupport, 0, len(input.Records))
		for _, record := range input.Records {
			support = append(support, models.TaxonomyDiscoverySupport{
				RecordID: record.ID, SourceHash: record.SourceHash,
				Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			})
		}

		other := slices.Clone(support)
		slices.Reverse(other)
		output.Candidates = []models.TaxonomyDiscoveryCandidate{
			{ID: uuid.New(), Label: "Payment timing", Support: support},
			{ID: uuid.New(), Label: "Account recovery", Support: other},
		}
		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
}

func TestTaxonomyDiscoverySharedCandidatesUseOrderedErasureLocks(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "shared-candidate-erasure", 4)
	stageTwoDiscoveryCandidates(t, fixture)
	// Reverse the physical support insertion order for the second original, while keeping four
	// supporters per candidate. Cascade iteration order must not determine candidate lock order.
	_, err := fixture.harness.db.Exec(t.Context(), `WITH saved AS (
 DELETE FROM taxonomy_discovery_support WHERE job_id=$1 AND feedback_record_id=$2
 RETURNING job_id,tenant_id,candidate_id,feedback_record_id,source_hash,evidence
 ) INSERT INTO taxonomy_discovery_support SELECT job_id,tenant_id,candidate_id,feedback_record_id,source_hash,evidence
 FROM saved ORDER BY candidate_id DESC`, fixture.job.ID, fixture.records[1])
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	eraseTwoDiscoverySourcesConcurrently(ctx, t, fixture)

	var discarded int

	err = fixture.harness.db.QueryRow(ctx, `SELECT count(*) FROM taxonomy_discovery_candidates
 WHERE job_id=$1 AND tenant_id=$2 AND discarded AND label=''`, fixture.job.ID, fixture.tenant).Scan(&discarded)
	require.NoError(t, err)
	require.Equal(t, 2, discarded)

	batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Nil(t, batch)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
}

func TestTaxonomyDiscoveryAllTenantSubjectErasureClearsEveryAffectedJobOnly(t *testing.T) {
	ctx := t.Context()
	subject := "discovery-subject-" + uuid.NewString()
	fixtures := make([]classificationJobFixture, 0, 3)

	for index := range 3 {
		fixture := newClassificationJobFixtureWithRecords(t, "discovery-bulk-erasure", 4)
		stageTwoDiscoveryCandidates(t, fixture)

		if index < 2 {
			_, err := fixture.harness.db.Exec(ctx, `UPDATE feedback_records SET user_id=$1 WHERE tenant_id=$2 AND id=ANY($3)`,
				subject, fixture.tenant, fixture.records[:2])
			require.NoError(t, err)
		}

		fixtures = append(fixtures, fixture)
	}

	groups, err := repository.NewFeedbackRecordsRepository(fixtures[0].harness.db).
		DeleteByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{UserID: subject})
	require.NoError(t, err)
	require.Len(t, groups, 2)

	for _, group := range groups {
		require.Len(t, group.IDs, 2)
	}

	for index, fixture := range fixtures {
		var cleared, intact int

		err := fixture.harness.db.QueryRow(ctx, `SELECT count(*) FILTER(WHERE discarded AND label=''),
 count(*) FILTER(WHERE NOT discarded AND label<>'') FROM taxonomy_discovery_candidates WHERE job_id=$1 AND tenant_id=$2`,
			fixture.job.ID, fixture.tenant).Scan(&cleared, &intact)
		require.NoError(t, err)

		if index < 2 {
			require.Equal(t, 2, cleared)
			require.Zero(t, intact)
		} else {
			require.Zero(t, cleared)
			require.Equal(t, 2, intact)
		}
	}
}
