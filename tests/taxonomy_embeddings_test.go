package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyInternalClassificationEmbeddingsRequireConfiguredProvider(t *testing.T) {
	fixture := newClassificationJobFixture(t, "embedding-not-configured")
	batch, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost,
		fixture.harness.server.URL+"/internal/v1/taxonomy/classification-embeddings", fixture.harness.internalToken,
		map[string]any{
			"tenant_id": fixture.tenant, "job_id": fixture.job.ID, "tree_id": fixture.tree.rootID,
			"tree_revision": 1, "query": false, "texts": []string{"Redacted topic"},
		}, http.StatusServiceUnavailable, nil)
}

func TestTaxonomyInternalClassificationEmbeddingsUseScopedConfiguredProvider(t *testing.T) {
	var calls atomic.Int32

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer synthetic-provider-key", r.Header.Get("Authorization"))

		var body struct {
			Model string          `json:"model"`
			Input json.RawMessage `json:"input"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			return
		}

		assert.Equal(t, "synthetic-embedding-model", body.Model)

		var texts []string
		if err := json.Unmarshal(body.Input, &texts); err != nil {
			var text string
			assert.NoError(t, json.Unmarshal(body.Input, &text))
			texts = []string{text}
		}

		data := make([]map[string]any, len(texts))
		for i := range texts {
			vector := make([]float32, models.EmbeddingVectorDimensions)

			vector[0] = 1
			if len(texts) == 1 && texts[0] == "zero-vector" {
				vector[0] = 0
			}

			data[i] = map[string]any{"object": "embedding", "index": i, "embedding": vector}
		}

		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"object": "list", "model": body.Model, "data": data, "usage": map[string]int{"prompt_tokens": 10, "total_tokens": 10},
		}))
	}))
	t.Cleanup(provider.Close)
	client, err := service.NewEmbeddingClient(t.Context(), service.EmbeddingClientConfig{
		Provider: service.EmbeddingProviderOpenAI, Model: "synthetic-embedding-model",
		ProviderAPIKey: "synthetic-provider-key", BaseURL: provider.URL, Normalize: false,
	})
	require.NoError(t, err)
	fixture := newLiveClassificationFixture(t, "embedding-provider", withTaxonomyEmbeddingClient(client),
		withTaxonomyEmbeddingModel("synthetic-embedding-model"))
	insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "fixture-manager", MutationID: uuid.New(),
	})
	require.NoError(t, err)

	url := fixture.harness.server.URL + "/internal/v1/taxonomy/classification-embeddings"
	body := map[string]any{
		"tenant_id": fixture.tenant, "job_id": job.ID, "tree_id": fixture.tree.rootID,
		"tree_revision": 1, "query": false, "texts": []string{"Delivery / Late delivery", "Support"},
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.apiKey, body, http.StatusUnauthorized, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, http.StatusConflict, nil)
	require.Equal(t, int32(0), calls.Load())
	batch, err := fixture.jobs.ClaimClassificationBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	var output models.TaxonomyEmbeddingResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, http.StatusOK, &output)
	require.Equal(t, "synthetic-embedding-model", output.Model)
	require.Len(t, output.Vectors, 2)

	for _, vector := range output.Vectors {
		require.Len(t, vector, models.EmbeddingVectorDimensions)
		require.InDelta(t, float32(1), vector[0], 1e-7)
	}

	for _, texts := range [][]string{
		strings.Split(strings.Repeat("topic,", 63)+"topic", ","),
		{strings.Repeat("é", 20_000)},
	} {
		body["texts"] = texts
		requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, http.StatusOK, &output)
		require.Len(t, output.Vectors, len(texts), "the exact supported input boundary must remain usable")
	}

	body["texts"] = []string{"Redacted original query"}
	body["query"] = true
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, http.StatusOK, &output)
	require.Len(t, output.Vectors, 1)

	body["texts"] = []string{"Delivery / Late delivery", "Support"}
	body["query"] = false

	t.Run("zero_vector", func(t *testing.T) {
		previous := body["texts"]

		body["texts"] = []string{"zero-vector"}
		defer func() { body["texts"] = previous }()

		requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, http.StatusServiceUnavailable, nil)
	})

	raw, marshalErr := json.Marshal(body)
	require.NoError(t, marshalErr)
	rawStatus := func(t *testing.T, content []byte, status int) {
		t.Helper()
		req, makeErr := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(content))
		require.NoError(t, makeErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+fixture.harness.internalToken)
		reply, callErr := fixture.harness.server.Client().Do(req)

		require.NoError(t, callErr)
		defer func() { require.NoError(t, reply.Body.Close()) }()

		require.Equal(t, status, reply.StatusCode)
	}
	t.Run("raw_body_at_limit", func(t *testing.T) {
		padded := append(bytes.Repeat([]byte(" "), (3<<20)-len(raw)), raw...)
		rawStatus(t, padded, http.StatusOK)
	})
	t.Run("raw_body_over_limit", func(t *testing.T) {
		padded := append(bytes.Repeat([]byte(" "), (3<<20)-len(raw)+1), raw...)
		rawStatus(t, padded, http.StatusRequestEntityTooLarge)
	})
	t.Run("malformed_unicode", func(t *testing.T) {
		malformed := bytes.Replace(raw, []byte("Delivery / Late delivery"), []byte(`\ud800`), 1)
		rawStatus(t, malformed, http.StatusBadRequest)
	})
	t.Run("malformed_utf8", func(t *testing.T) {
		malformed := bytes.Replace(raw, []byte("Delivery / Late delivery"), []byte{0xff}, 1)
		rawStatus(t, malformed, http.StatusBadRequest)
	})

	before := calls.Load()

	for _, change := range []struct {
		field  string
		value  any
		status int
	}{
		{"tenant_id", "foreign-dataset", http.StatusNotFound},
		{"tree_id", uuid.New(), http.StatusConflict},
		{"tree_revision", 2, http.StatusConflict},
		{"texts", strings.Split(strings.Repeat("valid,", 64)+"valid", ","), http.StatusBadRequest},
		{"texts", []string{""}, http.StatusBadRequest},
		{"texts", []string{strings.Repeat("é", 20_000) + "a"}, http.StatusBadRequest},
		{"texts", []string{"contains\x00nul"}, http.StatusBadRequest},
		{"unexpected", true, http.StatusBadRequest},
		{"query", true, http.StatusBadRequest},
	} {
		t.Run(change.field+"-"+http.StatusText(change.status), func(t *testing.T) {
			old := body[change.field]

			body[change.field] = change.value
			defer func() {
				if change.field == "unexpected" {
					delete(body, change.field)
				} else {
					body[change.field] = old
				}
			}()

			requestTaxonomyJSON(t.Context(), t, http.MethodPost, url, fixture.harness.internalToken, body, change.status, nil)
			require.Equal(t, before, calls.Load(), "rejected work must not reach the external embedding provider")
		})
	}
}
