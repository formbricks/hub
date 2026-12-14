package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRetrievalAcceptsOnlyTheVocabularyRevisionDispatchedWithStagedAdditions(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")

		var input struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		data := make([]map[string]any, len(input.Input))
		for index := range input.Input {
			vector := make([]float32, models.EmbeddingVectorDimensions)
			vector[0] = 1
			data[index] = map[string]any{"index": index, "embedding": vector, "object": "embedding"}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{
			"object": "list", "data": data, "model": "synthetic-model",
			"usage": map[string]int{"prompt_tokens": 1, "total_tokens": 1},
		}))
	}))
	t.Cleanup(provider.Close)
	embeddings, err := service.NewEmbeddingClient(t.Context(), service.EmbeddingClientConfig{
		Provider: service.EmbeddingProviderOpenAI, Model: "synthetic-model", ProviderAPIKey: "synthetic-key", BaseURL: provider.URL,
	})
	require.NoError(t, err)

	fixture := newLiveClassificationFixture(t, "staged-retrieval", withTaxonomyEmbeddingClient(embeddings),
		withTaxonomyEmbeddingModel("synthetic-model"))
	for range 3 {
		insertIncomingRecord(t, fixture)
	}

	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", TreeID: fixture.tree.rootID, ExpectedRevision: 1, MutationID: uuid.New(),
	})
	require.NoError(t, err)
	compute, _ := discoveryPublicationClient(t, fixture.tenant, uuid.New())
	_, err = newTaxonomyTestJobs(fixture.jobs, compute).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	batch, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.EqualValues(t, 2, batch.Request.TreeRevision)
	input := models.TaxonomyEmbeddingRequest{
		TenantID: fixture.tenant, JobID: job.ID, TreeID: batch.Request.TreeID,
		TreeRevision: batch.Request.TreeRevision, Texts: []string{"Additional supported theme"},
	}
	endpoint := fixture.harness.server.URL + "/internal/v1/taxonomy/classification-embeddings"

	var output models.TaxonomyEmbeddingResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.internalToken, input, http.StatusOK, &output)
	require.Len(t, output.Vectors, 1)

	for _, revision := range []int64{1, 3} {
		input.TreeRevision = revision
		requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.internalToken, input, http.StatusConflict, nil)
	}

	result, err := compute.ClassifyAnswers(t.Context(), batch.Request)
	require.NoError(t, err)
	finished, err := fixture.jobs.CheckpointClassificationBatch(t.Context(), *batch, result.Records)
	require.NoError(t, err)
	require.False(t, finished)
	finished, err = fixture.jobs.FinalizeClassificationJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	completed, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.State)
}
