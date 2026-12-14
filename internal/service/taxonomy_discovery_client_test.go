package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/observability"
)

func discoveryClientInput() models.TaxonomyDiscoverRequest {
	input := models.TaxonomyDiscoverRequest{
		TaxonomyClassifyRequest: classifyClientInput(),
		ExcludedConcepts:        []string{"Rejected support complaints"},
	}
	text := "Refunds are late 😀"
	digest := sha256.Sum256([]byte(text))

	input.Records = []models.TaxonomyClassifyRecord{}
	for _, identity := range []string{
		"30000000-0000-0000-0000-000000000001", "30000000-0000-0000-0000-000000000002",
		"30000000-0000-0000-0000-000000000003",
	} {
		input.Records = append(input.Records, models.TaxonomyClassifyRecord{
			ID: uuid.MustParse(identity), Text: text, SourceHash: hex.EncodeToString(digest[:]),
		})
	}

	return input
}

func discoveryClientReply(input models.TaxonomyDiscoverRequest) models.TaxonomyDiscoverResponse {
	support := make([]models.TaxonomyDiscoverySupport, 0, len(input.Records))
	for _, record := range input.Records {
		support = append(support, models.TaxonomyDiscoverySupport{
			RecordID: record.ID, SourceHash: record.SourceHash,
			Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 18}},
		})
	}

	return models.TaxonomyDiscoverResponse{
		TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
		Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
		Status:  models.TaxonomyClassifyCompleted, RecordsExamined: 3,
		Candidates: []models.TaxonomyDiscoveryCandidate{{
			ID:    uuid.MustParse("40000000-0000-0000-0000-000000000001"),
			Label: "Late refunds", Support: support,
		}},
		Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{"input_tokens": 100},
	}
}

func TestTaxonomyDiscoveryHTTPKeepsAppliedContextOriginalSupportAndUnicodeOffsets(t *testing.T) {
	input := discoveryClientInput()
	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/discover", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "Bearer synthetic-classify-token", r.Header.Get("Authorization"))
		assert.Equal(t, "discovery-request", r.Header.Get("X-Request-ID"))

		var dispatched models.TaxonomyDiscoverRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&dispatched))
		assert.Equal(t, input, dispatched)
		assert.NoError(t, json.NewEncoder(w).Encode(discoveryClientReply(input)))
	})
	ctx := context.WithValue(t.Context(), observability.RequestIDKey, "discovery-request")
	result, err := client.DiscoverTopics(ctx, input)
	require.NoError(t, err)
	require.Equal(t, discoveryClientReply(input), *result)
}

func discoveryWireReply(t *testing.T, input models.TaxonomyDiscoverRequest) map[string]any {
	t.Helper()

	raw, err := json.Marshal(discoveryClientReply(input))
	require.NoError(t, err)

	var result map[string]any
	require.NoError(t, json.Unmarshal(raw, &result))

	return result
}

func discoveryReplyCandidate(reply map[string]any) map[string]any {
	return reply["candidates"].([]any)[0].(map[string]any)
}

func discoveryReplySupport(reply map[string]any) []any {
	return discoveryReplyCandidate(reply)["support"].([]any)
}

func TestTaxonomyDiscoveryHTTPRejectsUnattributedOrUnverifiedProposals(t *testing.T) {
	tests := []struct {
		name   string
		change func(map[string]any)
	}{
		{"foreign tenant", func(reply map[string]any) { reply["tenant_id"] = "foreign-dataset" }},
		{"foreign job", func(reply map[string]any) { reply["job_id"] = "foreign-job" }},
		{"different tree", func(reply map[string]any) { reply["tree_id"] = uuid.NewString() }},
		{"changed revision", func(reply map[string]any) { reply["tree_revision"] = 8 }},
		{"unknown applied graph", func(reply map[string]any) { reply["context"].(map[string]any)["graph_id"] = "other" }},
		{"different context revision", func(reply map[string]any) { reply["context"].(map[string]any)["revision"] = 1 }},
		{"missing graph availability", func(reply map[string]any) { delete(reply["context"].(map[string]any), "graph_id") }},
		{"partial completed coverage", func(reply map[string]any) { reply["records_examined"] = 2 }},
		{"unknown outcome", func(reply map[string]any) { reply["status"] = "pending" }},
		{"failed candidates", func(reply map[string]any) {
			reply["status"] = "failed"
			reply["reason"] = "provider_unavailable"
			reply["records_examined"] = 0
		}},
		{"missing count", func(reply map[string]any) { delete(reply, "withheld_candidates") }},
		{"too many withheld", func(reply map[string]any) { reply["withheld_candidates"] = 64 }},
		{"empty completed provenance", func(reply map[string]any) { reply["provider"] = "" }},
		{"negative usage", func(reply map[string]any) { reply["usage"].(map[string]any)["input_tokens"] = -1 }},
		{"existing topic ID", func(reply map[string]any) {
			discoveryReplyCandidate(reply)["id"] = "20000000-0000-0000-0000-000000000001"
		}},
		{"foreign parent", func(reply map[string]any) { discoveryReplyCandidate(reply)["parent_id"] = uuid.NewString() }},
		{"cycle", func(reply map[string]any) {
			discoveryReplyCandidate(reply)["parent_id"] = discoveryReplyCandidate(reply)["id"]
		}},
		{"missing parent", func(reply map[string]any) { delete(discoveryReplyCandidate(reply), "parent_id") }},
		{"blank label", func(reply map[string]any) { discoveryReplyCandidate(reply)["label"] = "\t " }},
		{"over-limit label", func(reply map[string]any) { discoveryReplyCandidate(reply)["label"] = strings.Repeat("x", 2049) }},
		{"retired meaning", func(reply map[string]any) { discoveryReplyCandidate(reply)["label"] = "REJECTED SUPPORT COMPLAINTS" }},
		{"live alias", func(reply map[string]any) { discoveryReplyCandidate(reply)["label"] = "ＨＥＬＬＯ" }},
		{"two supporters", func(reply map[string]any) {
			discoveryReplyCandidate(reply)["support"] = discoveryReplySupport(reply)[:2]
		}},
		{"duplicate supporter", func(reply map[string]any) { claims := discoveryReplySupport(reply); claims[1] = claims[0] }},
		{"foreign supporter", func(reply map[string]any) {
			discoveryReplySupport(reply)[0].(map[string]any)["record_id"] = uuid.NewString()
		}},
		{"changed source", func(reply map[string]any) {
			discoveryReplySupport(reply)[0].(map[string]any)["source_hash"] = strings.Repeat("0", 64)
		}},
		{"UTF-16 offset", func(reply map[string]any) {
			discoveryReplySupport(reply)[0].(map[string]any)["evidence"].([]any)[0].(map[string]any)["end"] = 19
		}},
		{"copied quote", func(reply map[string]any) {
			discoveryReplySupport(reply)[0].(map[string]any)["evidence"].([]any)[0].(map[string]any)["quote"] = "Refunds are late"
		}},
		{"unknown property", func(reply map[string]any) { reply["unexpected"] = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := discoveryClientInput()
			reply := discoveryWireReply(t, input)
			tt.change(reply)

			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(reply))
			})
			result, err := client.DiscoverTopics(t.Context(), input)
			require.ErrorIs(t, err, ErrTaxonomyComputeInvalidResponse)
			require.Nil(t, result)
		})
	}
}

func TestTaxonomyDiscoveryHTTPCarriesExplicitUnfinishedStatesWithoutCandidates(t *testing.T) {
	for _, status := range []models.TaxonomyClassifyStatus{
		models.TaxonomyClassifyFailed, models.TaxonomyClassifyUnsupported, models.TaxonomyClassifyIncomplete,
	} {
		t.Run(string(status), func(t *testing.T) {
			input := discoveryClientInput()
			reply := discoveryClientReply(input)
			reason := "provider_unavailable"
			reply.Status, reply.Reason = status, &reason
			reply.Candidates, reply.RecordsExamined = []models.TaxonomyDiscoveryCandidate{}, 0
			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(reply))
			})
			result, err := client.DiscoverTopics(t.Context(), input)
			require.NoError(t, err)
			require.Equal(t, reply, *result)
		})
	}
}

func TestTaxonomyDiscoveryHTTPRejectsInvalidSnapshotsBeforeDispatch(t *testing.T) {
	tests := []struct {
		name   string
		change func(*models.TaxonomyDiscoverRequest)
		err    error
	}{
		{"source hash", func(input *models.TaxonomyDiscoverRequest) {
			input.Records[0].SourceHash = strings.Repeat("0", 64)
		}, ErrTaxonomyComputeInvalidInput},
		{"unattributed context", func(input *models.TaxonomyDiscoverRequest) {
			input.Context.Document = "foreign content"
		}, ErrTaxonomyComputeInvalidInput},
		{"exclusion count", func(input *models.TaxonomyDiscoverRequest) {
			input.ExcludedConcepts = make([]string, 10001)
		}, ErrTaxonomyComputeInputLimit},
		{"exclusion label size", func(input *models.TaxonomyDiscoverRequest) {
			input.ExcludedConcepts = []string{strings.Repeat("x", 2049)}
		}, ErrTaxonomyComputeInputLimit},
		{"malformed exclusion", func(input *models.TaxonomyDiscoverRequest) {
			input.ExcludedConcepts = []string{string([]byte{0xff})}
		}, ErrTaxonomyComputeInvalidInput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := discoveryClientInput()
			tt.change(&input)

			client := newClassifyHTTPClient(t, func(_ http.ResponseWriter, _ *http.Request) {
				t.Error("invalid input reached compute")
			})
			result, err := client.DiscoverTopics(t.Context(), input)
			require.ErrorIs(t, err, tt.err)
			require.Nil(t, result)
		})
	}
}
