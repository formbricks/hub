package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestDiscoveryResumeAfterPermanentFailurePreservesRemainingAttempts(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		attempt int
	}{
		{"fourth_attempt", 4},
		{"fifth_attempt", 5},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-permanent-resume", 35)
			ctx := t.Context()
			firstBatch := map[uuid.UUID]bool{}
			calls := 0

			client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1/discover", r.URL.Path)

				var input models.TaxonomyDiscoverRequest

				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
					return
				}

				calls++
				output := completedDiscovery(input)

				switch {
				case calls < scenario.attempt:
					reason := "invalid_output"
					output.Status, output.Reason, output.RecordsExamined = models.TaxonomyClassifyFailed, &reason, 0
				case calls == scenario.attempt:
					assert.Len(t, input.Records, 32)

					for _, record := range input.Records {
						firstBatch[record.ID] = true
					}

					reason := "provider_authentication"
					output.Status, output.Reason, output.RecordsExamined = models.TaxonomyClassifyUnsupported, &reason, 0
				case scenario.attempt == 5:
					assert.Len(t, input.Records, 3)

					for _, record := range input.Records {
						assert.False(t, firstBatch[record.ID], "Resume must skip exhausted discovery inputs")
					}
				}

				assert.NoError(t, json.NewEncoder(w).Encode(output))
			}))

			worker := newTaxonomyTestJobs(fixture.jobs, client)
			for attempt := 1; attempt <= scenario.attempt; attempt++ {
				finished, err := worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, attempt == scenario.attempt, finished)
			}

			status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "unsupported", status.State)
			require.Equal(t, "provider_authentication", *status.Reason)
			require.True(t, status.Resumable, "three undispatched originals still have attempts")

			resumed, err := fixture.jobs.ResumeJob(ctx, fixture.job.ID, resumeRequest(fixture))
			require.NoError(t, err)
			require.Equal(t, "queued", resumed.State)

			finished, err := worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.attempt == 5, finished)

			status, err = fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.attempt+1, calls)

			if scenario.attempt == 5 {
				require.EqualValues(t, 3, status.DiscoveryCompletedCount)
				require.False(t, status.Resumable, "only exhausted inputs remain")
			} else {
				require.EqualValues(t, 32, status.DiscoveryCompletedCount)
			}
		})
	}
}
