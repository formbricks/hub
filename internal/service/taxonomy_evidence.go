package service

import (
	"context"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// One prefix per original gives constant-time nonblank checks for overlapping rune spans.
// Discovery reuses it across candidates; validation remains bounded by input and response bytes.
type taxonomyEvidenceValidator struct {
	prefixes map[string][]int
}

func (validator *taxonomyEvidenceValidator) nonblankPrefix(ctx context.Context, text string) ([]int, error) {
	if prefix, ok := validator.prefixes[text]; ok {
		return prefix, nil
	}

	prefix := make([]int, 1, utf8.RuneCountInString(text)+1)
	for _, character := range text {
		if err := ctx.Err(); err != nil {
			return nil, computeTransportError(err)
		}

		count := prefix[len(prefix)-1]
		if !unicode.IsSpace(character) {
			count++
		}

		prefix = append(prefix, count)
	}

	if validator.prefixes == nil {
		validator.prefixes = make(map[string][]int)
	}

	validator.prefixes[text] = prefix

	return prefix, nil
}

func (validator *taxonomyEvidenceValidator) validate(ctx context.Context, wire []classificationWireAssignment,
	text string,
	topics map[uuid.UUID]*uuid.UUID) ([]models.TaxonomyClassifyAssignment,
	error,
) {
	if len(wire) > len(topics) {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	if len(wire) == 0 {
		return []models.TaxonomyClassifyAssignment{}, nil
	}

	prefix, err := validator.nonblankPrefix(ctx, text)
	if err != nil {
		return nil, err
	}

	seenTopics := make(map[uuid.UUID]struct{}, len(wire))

	result := make([]models.TaxonomyClassifyAssignment, 0, len(wire))
	for _, assignment := range wire {
		if assignment.TopicID == nil || assignment.Evidence == nil || len(*assignment.Evidence) == 0 {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		if _, known := topics[*assignment.TopicID]; !known {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		if _, duplicate := seenTopics[*assignment.TopicID]; duplicate {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		seenTopics[*assignment.TopicID] = struct{}{}
		seenSpans := make(map[[2]int]struct{}, len(*assignment.Evidence))

		evidence := make([]models.TaxonomyAssignmentEvidence, 0, len(*assignment.Evidence))
		for _, span := range *assignment.Evidence {
			if err := ctx.Err(); err != nil {
				return nil, computeTransportError(err)
			}

			if span.Start == nil || span.End == nil || *span.Start < 0 || *span.End <= *span.Start || *span.End > len(prefix)-1 {
				return nil, ErrTaxonomyComputeInvalidResponse
			}

			if prefix[*span.Start] == prefix[*span.End] {
				return nil, ErrTaxonomyComputeInvalidResponse
			}

			key := [2]int{*span.Start, *span.End}
			if _, duplicate := seenSpans[key]; duplicate {
				return nil, ErrTaxonomyComputeInvalidResponse
			}

			seenSpans[key] = struct{}{}

			evidence = append(evidence, models.TaxonomyAssignmentEvidence{Start: *span.Start, End: *span.End})
		}

		result = append(result, models.TaxonomyClassifyAssignment{TopicID: *assignment.TopicID, Evidence: evidence})
	}

	for id := range seenTopics {
		for parent := topics[id]; parent != nil; parent = topics[*parent] {
			if _, redundant := seenTopics[*parent]; redundant {
				return nil, ErrTaxonomyComputeInvalidResponse
			}
		}
	}

	return result, nil
}
