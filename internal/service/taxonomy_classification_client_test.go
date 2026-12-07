package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/observability"
)

func classifyClientInput() models.TaxonomyClassifyRequest {
	text := "Hi 😀 there"
	digest := sha256.Sum256([]byte(text))

	return models.TaxonomyClassifyRequest{
		TenantID: "dataset-a", JobID: "job-a", TreeID: uuid.MustParse("10000000-0000-0000-0000-000000000001"), TreeRevision: 7,
		Context: models.TaxonomyClassifyContext{GraphID: nil, Revision: 0, Document: ""},
		Topics: []models.TaxonomyClassifyTopic{
			{ID: uuid.MustParse("20000000-0000-0000-0000-000000000001"), Label: "Greeting", Aliases: []string{"Hello"}},
			{ID: uuid.MustParse("20000000-0000-0000-0000-000000000002"), Label: "Emoji", Aliases: []string{}},
		},
		Records: []models.TaxonomyClassifyRecord{{
			ID:         uuid.MustParse("30000000-0000-0000-0000-000000000001"),
			Text:       text,
			SourceHash: hex.EncodeToString(digest[:]),
			Question:   "What happened?",
		}},
	}
}

func classifyClientReply(input models.TaxonomyClassifyRequest) map[string]any {
	records := make([]any, 0, len(input.Records))
	for _, record := range input.Records {
		records = append(records, map[string]any{
			"id": record.ID.String(), "source_hash": record.SourceHash, "status": "completed", "reason": nil,
			"assignments": []any{
				map[string]any{"topic_id": input.Topics[0].ID.String(), "evidence": []any{map[string]any{"start": 0, "end": 2}}},
				map[string]any{"topic_id": input.Topics[1].ID.String(), "evidence": []any{map[string]any{"start": 3, "end": 4}}},
			},
			"provider": "synthetic-provider",
			"model":    "synthetic-model",
			"usage": map[string]any{
				"input_tokens":  7,
				"output_tokens": 9,
			},
			"chunks_completed": 1,
			"chunks_total":     1,
		})
	}

	return map[string]any{
		"tenant_id": input.TenantID, "job_id": input.JobID, "tree_id": input.TreeID.String(), "tree_revision": input.TreeRevision,
		"context": map[string]any{"graph_id": input.Context.GraphID, "revision": input.Context.Revision}, "records": records,
	}
}

func classifyReplyRecord(reply map[string]any) map[string]any {
	return reply["records"].([]any)[0].(map[string]any)
}

func classifyReplyAssignment(reply map[string]any) map[string]any {
	return classifyReplyRecord(reply)["assignments"].([]any)[0].(map[string]any)
}

func classifyReplySpan(reply map[string]any) map[string]any {
	return classifyReplyAssignment(reply)["evidence"].([]any)[0].(map[string]any)
}

func newClassifyHTTPClient(t *testing.T, handler http.HandlerFunc) *TaxonomyClient {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client,
		err := NewTaxonomyClient(TaxonomyClientConfig{
		ServiceURL:   server.URL,
		ServiceToken: "synthetic-classify-token",
	},
		server.Client())
	require.NoError(t, err)

	return client
}

func TestTaxonomyClassifyHTTPPreservesMultipleTopicsUnicodeAndActualContext(t *testing.T) {
	known := "known-unsynchronized"

	applied := "complete-context"
	for _, appliedContext := range []models.TaxonomyClassifyContext{
		{GraphID: nil, Revision: 0, Document: ""},
		{GraphID: &known, Revision: 0, Document: ""},
		{GraphID: &applied, Revision: 4, Document: `{"schemaVersion":1,"sections":[]}`},
	} {
		t.Run(stringOrEmpty(appliedContext.GraphID), func(t *testing.T) {
			input := classifyClientInput()
			input.Context = appliedContext

			var calls atomic.Int32

			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, "/v1/classify", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "Bearer synthetic-classify-token", r.Header.Get("Authorization"))
				assert.Equal(t, "classification-request", r.Header.Get("X-Request-ID"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

				var sent models.TaxonomyClassifyRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
				assert.Equal(t, input, sent)
				assert.NoError(t, json.NewEncoder(w).Encode(classifyClientReply(input)))
			})
			ctx := context.WithValue(context.Background(), observability.RequestIDKey, "classification-request")
			result, err := client.ClassifyAnswers(ctx, input)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, input.Context.GraphID, result.Context.GraphID)
			require.Equal(t, input.Context.Revision, result.Context.Revision)
			require.Len(t, result.Records[0].Assignments, 2)
			require.Equal(t, models.TaxonomyAssignmentEvidence{Start: 3, End: 4}, result.Records[0].Assignments[1].Evidence[0])
		})
	}
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return "unavailable"
	}

	return *value
}

func TestTaxonomyClassifyHTTPKeepsUnmatchedAndUnavailableStatesDistinct(t *testing.T) {
	for _, state := range []struct {
		status,
		reason string
	}{
		{
			"completed",
			"",
		},
		{
			"failed",
			"provider_unavailable",
		},
		{
			"unsupported",
			"per_answer_processing_disabled",
		},
		{
			"incomplete",
			"processing_budget_exhausted",
		},
	} {
		t.Run(state.status, func(t *testing.T) {
			input := classifyClientInput()
			reply := classifyClientReply(input)
			record := classifyReplyRecord(reply)
			record["status"] = state.status

			record["assignments"] = []any{}
			if state.reason != "" {
				record["reason"] = state.reason
				record["chunks_completed"] = 0
			}

			if state.status == "unsupported" {
				record["chunks_completed"] = nil
				record["chunks_total"] = nil
			}

			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(reply))
			})
			result, err := client.ClassifyAnswers(context.Background(), input)
			require.NoError(t, err)
			require.Equal(t, models.TaxonomyClassifyStatus(state.status), result.Records[0].Status)
			require.Empty(t, result.Records[0].Assignments)
		})
	}
}

func TestTaxonomyClassifyHTTPResponseByteBoundary(t *testing.T) {
	input := classifyClientInput()
	raw, err := json.Marshal(classifyClientReply(input))
	require.NoError(t, err)

	for _, extra := range []int{0, 1} {
		t.Run(strconv.Itoa(extra), func(t *testing.T) {
			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(raw)
				_, _ = io.WriteString(w, strings.Repeat(" ", models.TaxonomyClassifyBodyBytes-len(raw)+extra))
			})

			result, err := client.ClassifyAnswers(context.Background(), input)
			if extra == 0 {
				require.NoError(t, err)
				require.NotNil(t, result)
			} else {
				require.ErrorIs(t, err, ErrTaxonomyClassificationResponseLimit)
				require.Nil(t, result)
			}
		})
	}
}

func TestTaxonomyClassifyHTTPRejectsOverBudgetRequestBeforeDispatch(t *testing.T) {
	input := classifyClientInput()

	input.Topics = make([]models.TaxonomyClassifyTopic, 2)
	for index := range input.Topics {
		input.Topics[index] = models.TaxonomyClassifyTopic{
			ID:    uuid.New(),
			Label: "Historical vocabulary",
			Aliases: make([]string,
				models.TaxonomyClassifyAliasLimit),
		}
		for alias := range input.Topics[index].Aliases {
			input.Topics[index].Aliases[alias] = strings.Repeat("\x01", models.TaxonomyClassifyLabelCharacters)
		}
	}

	var calls atomic.Int32

	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	result, err := client.ClassifyAnswers(context.Background(), input)
	require.ErrorIs(t, err, ErrTaxonomyClassificationInputLimit)
	require.Nil(t, result)
	require.Zero(t, calls.Load())
}

func TestTaxonomyClassifyHTTPInvalidSourceNeverReachesCompute(t *testing.T) {
	input := classifyClientInput()
	input.Records[0].SourceHash = strings.Repeat("0", 64)

	var calls atomic.Int32

	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	result, err := client.ClassifyAnswers(context.Background(), input)
	require.ErrorIs(t, err, ErrTaxonomyClassificationInvalidInput)
	require.Nil(t, result)
	require.Zero(t, calls.Load())
}

func TestTaxonomyClassifyHTTPHonorsCancellationAndSanitizesRemoteFailure(t *testing.T) {
	t.Run("caller cancellation closes the real request", func(t *testing.T) {
		started := make(chan struct{})
		closed := make(chan struct{})
		client := newClassifyHTTPClient(t, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)

			close(started)

			select {
			case <-r.Context().Done():
				close(closed)
			case <-time.After(10 * time.Second):
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)

		go func() {
			_, err := client.ClassifyAnswers(ctx, classifyClientInput())
			done <- err
		}()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("classification request never started")
		}

		cancel()

		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrTaxonomyClassificationUnavailable)
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("caller cancellation did not stop compute request")
		}

		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("remote request remained active")
		}
	})
	t.Run("remote status omits response content", func(t *testing.T) {
		client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "customer text and a secret")
		})
		result, err := client.ClassifyAnswers(context.Background(), classifyClientInput())
		require.ErrorIs(t, err, ErrTaxonomyServiceUnexpectedStatus)
		require.NotContains(t, err.Error(), "customer")
		require.NotContains(t, err.Error(), "secret")
		require.Nil(t, result)
	})
}
