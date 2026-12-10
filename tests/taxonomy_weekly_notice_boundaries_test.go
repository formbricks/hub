package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyWeeklyNoticePagesCurrentNamesWithoutRevivingRemovedTopics(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-paged-notice")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)

	for range 3 {
		insertIncomingRecord(t, fixture)
	}

	job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			output := completedDiscovery(input)

			support := make([]models.TaxonomyDiscoverySupport, 0, 3)
			for _, record := range input.Records {
				support = append(support, models.TaxonomyDiscoverySupport{
					RecordID: record.ID, SourceHash: record.SourceHash,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				})
			}

			for index := range 21 {
				output.Candidates = append(output.Candidates, models.TaxonomyDiscoveryCandidate{
					ID: uuid.New(), Label: fmt.Sprintf("Supported theme %02d", index), Support: support,
				})
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(output))

			return
		}

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	for batch := range 2 {
		finished, processErr := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
			ProcessBatch(t.Context(), fixture.tenant, job.ID)
		require.NoError(t, processErr)
		require.Equal(t, batch == 1, finished)
	}

	base := fixture.harness.server.URL
	query := url.Values{"tenant_id": {fixture.tenant}}
	endpoint := func(values url.Values) string { return taxonomyURL(base, "/v1/taxonomy/weekly-additions", values) }

	var first, second models.TaxonomyWeeklyAdditions
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusOK, &first)
	require.Len(t, first.Topics, 20)
	require.NotNil(t, first.NextAfter)
	require.Equal(t, first.Topics[19].ID, *first.NextAfter)
	query.Set("job_id", job.ID.String())
	query.Set("after", first.NextAfter.String())
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusOK, &second)
	require.Len(t, second.Topics, 1)
	require.Nil(t, second.NextAfter)

	for _, topic := range first.Topics {
		require.NotEqual(t, topic.ID, second.Topics[0].ID)
	}

	query.Set("tenant_id", "another-dataset")
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusConflict, nil)

	query = url.Values{"tenant_id": {fixture.tenant}}
	for _, invalid := range []url.Values{
		{},
		{"tenant_id": {fixture.tenant}, "after": {first.NextAfter.String()}},
		{"tenant_id": {fixture.tenant}, "job_id": {"invalid"}},
		{"tenant_id": {fixture.tenant}, "limit": {"0"}},
		{"tenant_id": {fixture.tenant}, "limit": {"101"}},
		{"tenant_id": {fixture.tenant}, "limit": {"2", "3"}},
		{"tenant_id": {fixture.tenant}, "support": {"true"}},
	} {
		requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(invalid), fixture.harness.apiKey, nil, http.StatusBadRequest, nil)
	}

	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), "invalid-api-key", nil, http.StatusUnauthorized, nil)

	renamed := first.Topics[0].ID
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, base+"/v1/taxonomy/topics/"+renamed.String(), fixture.harness.apiKey,
		models.RenameTaxonomyTopicRequest{
			TenantID:         fixture.tenant,
			ActorID:          "manager",
			ExpectedRevision: 2,
			MutationID:       uuid.New(),
			Label:            "Current public name",
		}, http.StatusOK, nil)

	removed := first.Topics[1].ID
	requestTaxonomyJSON(t.Context(), t, http.MethodDelete, base+"/v1/taxonomy/topics/"+removed.String(), fixture.harness.apiKey,
		models.RemoveTaxonomyTopicRequest{
			TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 3,
			MutationID: uuid.New(),
		}, http.StatusOK, nil)
	query.Set("limit", "100")

	var current models.TaxonomyWeeklyAdditions
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusOK, &current)
	require.Len(t, current.Topics, 20)

	for _, topic := range current.Topics {
		require.NotEqual(t, removed, topic.ID)

		if topic.ID == renamed {
			require.Equal(t, "Current public name", topic.Label)
		}
	}

	replacement := seedDirectoryTree(t.Context(), t, fixture.harness.db, fixture.tenant, "directory", "Fresh tree", "Fresh leaf")
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs SET run_id=$2
 WHERE tenant_id=$1 AND scope_type='directory' AND source_type='' AND source_id='' AND field_id=''`, fixture.tenant, replacement.runID)
	require.NoError(t, err)
	query.Set("job_id", job.ID.String())
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusConflict, nil)
	query.Del("job_id")
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint(query), fixture.harness.apiKey, nil, http.StatusOK, &current)
	require.Nil(t, current.JobID)
	require.Empty(t, current.Topics)
}
