package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCancelledComputeResponseValidationCannotReturnACompletedAnswer(t *testing.T) {
	input := classifyClientInput()
	raw, err := json.Marshal(classifyClientReply(input))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	output, err := readClassificationResponse(ctx, raw, input)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, output)
	output, err = readClassificationResponse(t.Context(), raw, input)
	require.NoError(t, err)
	require.Len(t, output.Records[0].Assignments, 2)
}

func TestComputeProvenanceRejectsPostgresInvalidNUL(t *testing.T) {
	for _, field := range []string{"provider", "model"} {
		t.Run(field, func(t *testing.T) {
			provider, model := "provider", "model"
			if field == "provider" {
				provider += "\x00suffix"
			} else {
				model += "\x00suffix"
			}

			usage := map[string]*int64{}
			_, err := readComputeProvenance(&provider, &model, &usage)
			require.ErrorIs(t, err, ErrTaxonomyComputeInvalidResponse)
		})
	}

	provider, model := "prøvider", "modèle"
	usage := map[string]*int64{}
	_, err := readComputeProvenance(&provider, &model, &usage)
	require.NoError(t, err)
}

func TestOverlappingEvidenceValidationDoesNotAllocateEachSourceSlice(t *testing.T) {
	id := uuid.New()
	topics := map[uuid.UUID]*uuid.UUID{id: nil}
	text := strings.Repeat("é", 20000)

	spans := make([]classificationWireEvidence, 1000)
	for index := range spans {
		start, end := index, 20000
		spans[index] = classificationWireEvidence{Start: &start, End: &end}
	}

	wire := []classificationWireAssignment{{TopicID: &id, Evidence: &spans}}
	allocations := testing.AllocsPerRun(2, func() {
		assignments, err := (&taxonomyEvidenceValidator{}).validate(t.Context(), wire, text, topics)
		require.NoError(t, err)
		require.Len(t, assignments, 1)
		require.Len(t, assignments[0].Evidence, len(spans))
	})
	require.Less(t, allocations, float64(100), "valid overlapping evidence must not copy its long source once per span")
}
