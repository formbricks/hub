package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyComputePreservesPermanentProviderErrors(t *testing.T) {
	for _, reason := range []string{
		"provider_invalid_request", "unsupported_schema", "provider_authentication", "provider_permission",
	} {
		t.Run(reason, func(t *testing.T) {
			t.Run("discovery", func(t *testing.T) {
				input := discoveryClientInput()
				reply := discoveryClientReply(input)
				reply.Status, reply.Reason = models.TaxonomyClassifyUnsupported, &reason
				reply.Candidates, reply.RecordsExamined = []models.TaxonomyDiscoveryCandidate{}, 0
				client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
					assert.NoError(t, json.NewEncoder(w).Encode(reply))
				})
				result, err := client.DiscoverTopics(t.Context(), input)
				require.NoError(t, err)
				require.Equal(t, reply, *result)
			})
			t.Run("classification", func(t *testing.T) {
				input := classifyClientInput()
				reply := classifyClientReply(input)
				record := classifyReplyRecord(reply)
				record["status"], record["reason"] = "unsupported", reason
				record["assignments"], record["chunks_completed"] = []any{}, 0
				client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
					assert.NoError(t, json.NewEncoder(w).Encode(reply))
				})
				result, err := client.ClassifyAnswers(t.Context(), input)
				require.NoError(t, err)
				require.Len(t, result.Records, 1)
				require.Equal(t, models.TaxonomyClassifyUnsupported, result.Records[0].Status)
				require.Equal(t, reason, *result.Records[0].Reason)
			})
		})
	}
}
