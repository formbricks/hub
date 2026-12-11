package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyClassifyHTTPFencesEnvelopeAndIsolatesIdentifiedRecordFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"foreign tenant", func(response map[string]any) {
			response["tenant_id"] = "foreign"
		}},
		{"foreign job", func(response map[string]any) {
			response["job_id"] = "foreign"
		}},
		{"foreign tree", func(response map[string]any) {
			response["tree_id"] = uuid.New().String()
		}},
		{"stale tree", func(response map[string]any) {
			response["tree_revision"] = 6
		}},
		{"mixed graph identity", func(response map[string]any) {
			response["context"].(map[string]any)["graph_id"] = "desired-but-not-applied"
		}},
		{"mixed graph revision", func(response map[string]any) {
			response["context"].(map[string]any)["revision"] = 1
		}},
		{"missing nullable graph identity", func(response map[string]any) {
			delete(response["context"].(map[string]any), "graph_id")
		}},
		{"missing records", func(response map[string]any) {
			delete(response, "records")
		}},
		{"null records", func(response map[string]any) {
			response["records"] = nil
		}},
		{"missing record", func(response map[string]any) { response["records"] = []any{} }},
		{"foreign record", func(response map[string]any) {
			classifyReplyRecord(response)["id"] = uuid.New().String()
		}},
		{"missing record ID", func(response map[string]any) {
			delete(classifyReplyRecord(response), "id")
		}},
		{"stale source", func(response map[string]any) {
			classifyReplyRecord(response)["source_hash"] = strings.Repeat("0", 64)
		}},
		{"null source", func(response map[string]any) {
			classifyReplyRecord(response)["source_hash"] = nil
		}},
		{"unknown status", func(response map[string]any) {
			classifyReplyRecord(response)["status"] = "pending"
		}},
		{"partial completed answer", func(response map[string]any) {
			classifyReplyRecord(response)["chunks_total"] = 2
		}},
		{"missing completed chunk counts", func(response map[string]any) {
			delete(classifyReplyRecord(response), "chunks_completed")
			delete(classifyReplyRecord(response), "chunks_total")
		}},
		{"negative completed count", func(response map[string]any) {
			classifyReplyRecord(response)["chunks_completed"] = -1
		}},
		{"completed reason", func(response map[string]any) {
			classifyReplyRecord(response)["reason"] = "provider_unavailable"
		}},
		{"blank completed provider", func(response map[string]any) {
			classifyReplyRecord(response)["provider"] = " "
		}},
		{"missing completed model", func(response map[string]any) {
			delete(classifyReplyRecord(response), "model")
		}},
		{"missing assignments", func(response map[string]any) {
			delete(classifyReplyRecord(response), "assignments")
		}},
		{"oversized provider metadata", func(response map[string]any) {
			classifyReplyRecord(response)["provider"] = strings.Repeat("p", models.TaxonomyClassifyMetadataBytes+1)
		}},
		{"oversized model metadata", func(response map[string]any) {
			classifyReplyRecord(response)["model"] = strings.Repeat("m", models.TaxonomyClassifyMetadataBytes+1)
		}},
		{"oversized usage key", func(response map[string]any) {
			classifyReplyRecord(response)["usage"] = map[string]any{
				strings.Repeat("k", models.TaxonomyClassifyUsageKeyBytes+1): 1,
			}
		}},
		{"null assignments", func(response map[string]any) {
			classifyReplyRecord(response)["assignments"] = nil
		}},
		{"unknown topic", func(response map[string]any) {
			classifyReplyAssignment(response)["topic_id"] = uuid.New().String()
		}},
		{"duplicate topic", func(response map[string]any) {
			a := classifyReplyAssignment(response)
			classifyReplyRecord(response)["assignments"] = []any{a, a}
		}},
		{"missing evidence", func(response map[string]any) {
			delete(classifyReplyAssignment(response), "evidence")
		}},
		{"null evidence", func(response map[string]any) {
			classifyReplyAssignment(response)["evidence"] = nil
		}},
		{"empty evidence", func(response map[string]any) { classifyReplyAssignment(response)["evidence"] = []any{} }},
		{"missing evidence start", func(response map[string]any) {
			delete(classifyReplySpan(response), "start")
		}},
		{"negative evidence", func(response map[string]any) {
			classifyReplySpan(response)["start"] = -1
		}},
		{"reversed evidence", func(response map[string]any) {
			classifyReplySpan(response)["start"] = 2
			classifyReplySpan(response)["end"] = 1
		}},
		{"byte-based Unicode evidence", func(response map[string]any) {
			classifyReplySpan(response)["end"] = len("Hi 😀 there")
		}},
		{"whitespace evidence", func(response map[string]any) {
			classifyReplySpan(response)["start"] = 2
			classifyReplySpan(response)["end"] = 3
		}},
		{"duplicate evidence", func(response map[string]any) {
			span := classifyReplySpan(response)
			classifyReplyAssignment(response)["evidence"] = []any{span, span}
		}},
		{"copied evidence quote", func(response map[string]any) {
			classifyReplySpan(response)["quote"] = "customer text DO_NOT_LEAK"
		}},
		{"negative usage", func(response map[string]any) {
			classifyReplyRecord(response)["usage"] = map[string]any{"input_tokens": -1}
		}},
		{"unsafe numeric usage", func(response map[string]any) {
			classifyReplyRecord(response)["usage"] = map[string]any{"input_tokens": int64(1 << 53)}
		}},
		{"missing usage", func(response map[string]any) {
			delete(classifyReplyRecord(response), "usage")
		}},
		{"null usage counter", func(response map[string]any) {
			classifyReplyRecord(response)["usage"] = map[string]any{"input_tokens": nil}
		}},
		{"usage key content", func(response map[string]any) {
			classifyReplyRecord(response)["usage"] = map[string]any{"customer@example.com": 1}
		}},
		{"excessive usage dimensions", func(response map[string]any) {
			usage := map[string]any{}
			for i := range 65 {
				usage[fmt.Sprintf("tokens_%02d", i)] = 1
			}

			classifyReplyRecord(response)["usage"] = usage
		}},
		{"failed answer with partial matches", func(response map[string]any) {
			classifyReplyRecord(response)["status"] = "failed"
			classifyReplyRecord(response)["reason"] = "provider_unavailable"
			classifyReplyRecord(response)["chunks_completed"] = 0
		}},
		{"unknown failure text", func(response map[string]any) {
			classifyReplyRecord(response)["status"] = "failed"
			classifyReplyRecord(response)["assignments"] = []any{}
			classifyReplyRecord(response)["reason"] = "DO_NOT_LEAK"
		}},
		{"unknown nested member", func(response map[string]any) {
			classifyReplyRecord(response)["credentials"] = "DO_NOT_LEAK"
		}},
	}
	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			input := classifyClientInput()
			reply := classifyClientReply(input)
			scenario.mutate(reply)

			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(reply))
			})
			result, err := client.ClassifyAnswers(context.Background(), input)

			switch scenario.name {
			case "foreign tenant", "foreign job", "foreign tree", "stale tree", "mixed graph identity", "mixed graph revision",
				"missing nullable graph identity", "missing records", "null records", "missing record", "foreign record", "missing record ID":
				require.ErrorIs(t, err, ErrTaxonomyComputeInvalidResponse)
				require.Nil(t, result)
				require.NotContains(t, err.Error(), "DO_NOT_LEAK")
			default:
				require.NoError(t, err)
				require.Len(t, result.Records, 1)
				require.Equal(t, models.TaxonomyClassifyFailed, result.Records[0].Status)
				require.Equal(t, "invalid_output", *result.Records[0].Reason)
				require.Empty(t, result.Records[0].Assignments)
				require.Empty(t, result.Records[0].Usage)
				require.Empty(t, result.Records[0].Provider)
			}
		})
	}
}

func TestTaxonomyClassifyHTTPAcceptsMetadataAndUsageBoundaries(t *testing.T) {
	input := classifyClientInput()
	reply := classifyClientReply(input)
	record := classifyReplyRecord(reply)
	record["provider"] = strings.Repeat("😀", models.TaxonomyClassifyMetadataBytes/4)
	record["model"] = strings.Repeat("😀", models.TaxonomyClassifyMetadataBytes/4)

	usage := make(map[string]any, models.TaxonomyClassifyUsageDimensions)
	for index := range models.TaxonomyClassifyUsageDimensions {
		usage[fmt.Sprintf("key_%060d", index)] = models.TaxonomyClassifyUsageMaxCount
	}

	zeroKey := fmt.Sprintf("key_%060d", 0)
	usage[zeroKey] = int64(0)

	record["usage"] = usage
	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(reply))
	})
	result, err := client.ClassifyAnswers(context.Background(), input)
	require.NoError(t, err)
	require.Len(t, result.Records[0].Usage, models.TaxonomyClassifyUsageDimensions)
	require.Zero(t, result.Records[0].Usage[zeroKey])
}

func TestTaxonomyClassifyHTTPRejectsDuplicateRecordsWithTheCorrectCardinality(t *testing.T) {
	input := classifyClientInput()
	second := input.Records[0]
	second.ID = uuid.New()
	input.Records = append(input.Records, second)
	reply := classifyClientReply(input)
	records := reply["records"].([]any)
	records[1] = records[0]
	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(reply))
	})
	result, err := client.ClassifyAnswers(context.Background(), input)
	require.ErrorIs(t, err, ErrTaxonomyComputeInvalidResponse)
	require.Nil(t, result)
}

func TestTaxonomyClassifyHTTPRejectsRedundantDirectAncestors(t *testing.T) {
	input := classifyClientInput()
	input.Topics[1].ParentID = &input.Topics[0].ID
	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(classifyClientReply(input)))
	})
	result, err := client.ClassifyAnswers(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyClassifyFailed, result.Records[0].Status)
	require.Empty(t, result.Records[0].Assignments)
}

func TestTaxonomyClassifyHTTPRejectsMalformedUnicodeAndDuplicateMembers(t *testing.T) {
	input := classifyClientInput()
	raw, err := json.Marshal(classifyClientReply(input))
	require.NoError(t, err)

	for name, invalid := range map[string][]byte{
		"invalid UTF8":   bytes.Replace(raw, []byte("synthetic-model"), []byte{0xff}, 1),
		"unpaired UTF16": bytes.Replace(raw, []byte("synthetic-model"), []byte(`\ud800`), 1),
		"duplicate member": bytes.Replace(raw,
			[]byte(`"tenant_id":"dataset-a"`),
			[]byte(`"tenant_id":"dataset-a","tenant_id":"dataset-a"`),
			1),
	} {
		t.Run(name, func(t *testing.T) {
			client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(invalid)
			})
			result, err := client.ClassifyAnswers(context.Background(), input)
			require.ErrorIs(t, err, ErrTaxonomyComputeInvalidResponse)
			require.Nil(t, result)
		})
	}
}

func TestTaxonomyClassifyHTTPKeepsValidPeersOfMalformedIdentifiedOutput(t *testing.T) {
	input := classifyClientInput()
	peer := input.Records[0]
	peer.ID = uuid.New()
	input.Records = append(input.Records, peer)
	reply := classifyClientReply(input)
	classifyReplySpan(reply)["end"] = -1
	client := newClassifyHTTPClient(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(reply))
	})
	output, err := client.ClassifyAnswers(t.Context(), input)
	require.NoError(t, err)
	require.Len(t, output.Records, 2)
	require.Equal(t, models.TaxonomyClassifyFailed, output.Records[0].Status)
	require.Empty(t, output.Records[0].Assignments)
	require.Equal(t, peer.ID, output.Records[1].ID)
	require.Equal(t, models.TaxonomyClassifyCompleted, output.Records[1].Status)
	require.Len(t, output.Records[1].Assignments, 2)
	require.EqualValues(t, 7, output.Records[1].Usage["input_tokens"])
}
