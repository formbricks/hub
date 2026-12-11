package tests

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyWeeklyPauseDuringComputeRejectsLateResults(t *testing.T) {
	for _, phase := range []string{"discovery", "classification"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "weekly-pause-in-flight-"+phase)
			setTaxonomyAutomation(t, fixture, true)
			ageWeeklyDataset(t, fixture)

			for range 3 {
				fixture.records = append(fixture.records, insertIncomingRecord(t, fixture))
			}

			job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, job)

			fixture.job = job
			if phase == "classification" {
				finishDiscoveryWithoutAdditions(t, fixture)
			}

			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requestTaxonomyJSON(request.Context(), t, http.MethodPatch,
					fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings", fixture.harness.apiKey,
					map[string]any{
						"taxonomy_automation_enabled": false,
						"taxonomy_automation_expected_updated_at": currentAutomationTimestamp(
							request.Context(), t,
							fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
							fixture.harness.apiKey,
						),
					}, http.StatusOK, nil)

				if phase == "discovery" {
					assert.Equal(t, "/v1/discover", request.URL.Path)

					var input models.TaxonomyDiscoverRequest
					if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
						return
					}

					assert.NoError(t, json.NewEncoder(writer).Encode(completedDiscovery(input)))
				} else {
					assert.Equal(t, "/v1/classify", request.URL.Path)

					var input models.TaxonomyClassifyRequest
					if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
						return
					}

					assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
				}
			}))
			finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
			require.NoError(t, err)
			require.True(t, finished, "pausing while HTTP runs must terminate automatic work before checkpoint/publication")
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
			require.NoError(t, err)
			require.Equal(t, "stale", status.State)
			require.NotNil(t, status.Reason)
			require.Equal(t, "automation_paused", *status.Reason)

			for _, record := range fixture.records {
				assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
				require.NoError(t, err)
				require.Empty(t, assignments.Assignments, "paused HTTP result cannot publish links")
			}

			var notice models.TaxonomyWeeklyAdditions
			requestTaxonomyJSON(t.Context(), t, http.MethodGet,
				taxonomyURL(fixture.harness.server.URL, "/v1/taxonomy/weekly-additions", url.Values{"tenant_id": {fixture.tenant}}),
				fixture.harness.apiKey, nil, http.StatusOK, &notice)
			require.Nil(t, notice.JobID)
			require.Empty(t, notice.Topics)
			setTaxonomyAutomation(t, fixture, true)
			resumed, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, resumed, "a pause cannot consume the due week")
			require.NotEqual(t, job.ID, resumed.ID)
		})
	}
}
