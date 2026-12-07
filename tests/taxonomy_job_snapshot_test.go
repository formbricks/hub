package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func observedClassificationClient(t *testing.T, fixture classificationJobFixture) (
	*service.TaxonomyClient, <-chan models.TaxonomyClassifyRequest,
) {
	t.Helper()

	dispatched := make(chan models.TaxonomyClassifyRequest, 2)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		dispatched <- input

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))

	return client, dispatched
}

func nextDispatchedClassification(t *testing.T, dispatched <-chan models.TaxonomyClassifyRequest) models.TaxonomyClassifyRequest {
	t.Helper()

	select {
	case input := <-dispatched:
		return input
	case <-time.After(time.Second):
		t.Fatal("classification did not reach the compute HTTP boundary")

		return models.TaxonomyClassifyRequest{}
	}
}

func TestTaxonomyRefreshRechecksEarlierCompletedBatchAtPublication(t *testing.T) {
	for _, change := range []string{"question", "erasure"} {
		t.Run(change, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "earlier-"+change, 33)
			finishDiscoveryWithoutAdditions(t, fixture)
			client, dispatched := observedClassificationClient(t, fixture)
			worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
			finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.False(t, finished)
			first := nextDispatchedClassification(t, dispatched)
			require.Len(t, first.Records, 32)

			earlier := first.Records[0].ID
			if change == "question" {
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET field_label='Revised question'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, earlier)
			} else {
				_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
					fixture.tenant, earlier)
			}

			require.NoError(t, err)
			finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			if change == "question" {
				require.Equal(t, "stale", status.State)
			} else {
				require.Equal(t, "completed", status.State)
				require.Equal(t, int64(32), status.CompletedCount)
				require.Equal(t, int64(1), status.ExcludedCount)
			}

			for _, record := range fixture.records {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
				if change == "erasure" && record == earlier {
					require.ErrorIs(t, readErr, huberrors.ErrNotFound)

					continue
				}

				require.NoError(t, readErr)

				if change == "question" {
					require.Empty(t, assignments.Assignments)
				} else {
					require.Len(t, assignments.Assignments, 1)
				}
			}
		})
	}
}

func TestTaxonomyRefreshFailedDeliveryKeepsAppliedContext(t *testing.T) {
	fixture := newClassificationJobFixture(t, "context-fallback")
	body := map[string]any{
		"tenant_id": fixture.tenant, "configuration_revision": 1,
		"graph_id": "applied-graph", "graph_revision": 1,
		"document": map[string]any{"schemaVersion": 1, "sections": []any{}},
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context",
		fixture.harness.apiKey, body, http.StatusOK, nil)

	var job models.TaxonomyJob
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/refresh", fixture.harness.apiKey,
		map[string]any{
			"tenant_id": fixture.tenant, "tree_id": fixture.tree.rootID, "expected_revision": 1,
			"actor_id": "fixture-manager", "mutation_id": uuid.New(),
		}, http.StatusAccepted, &job)

	body["configuration_revision"], body["graph_revision"] = 2, 2
	body["document"] = map[string]any{"schemaVersion": 2, "sections": []any{}}
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context",
		fixture.harness.apiKey, body, http.StatusBadRequest, nil)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	input := nextDispatchedClassification(t, dispatched)
	require.NotNil(t, input.Context.GraphID)
	require.Equal(t, "applied-graph", *input.Context.GraphID)
	require.Equal(t, int64(1), input.Context.Revision)

	var document models.KnowledgeGraphContextDocument
	require.NoError(t, json.Unmarshal([]byte(input.Context.Document), &document))
	require.Equal(t, 1, document.SchemaVersion)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, int64(1), *assignments.Assignments[0].ContextRevision)
}
