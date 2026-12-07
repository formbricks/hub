package service

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

type classificationWireContext struct {
	GraphID  jsontext.Value `json:"graph_id"`
	Revision *int64         `json:"revision"`
}
type classificationWireEvidence struct {
	Start *int `json:"start"`
	End   *int `json:"end"`
}
type classificationWireAssignment struct {
	TopicID  *uuid.UUID                    `json:"topic_id"`
	Evidence *[]classificationWireEvidence `json:"evidence"`
}
type classificationWireRecord struct {
	ID              *uuid.UUID                      `json:"id"`
	SourceHash      *string                         `json:"source_hash"`
	Status          *models.TaxonomyClassifyStatus  `json:"status"`
	Reason          *string                         `json:"reason"`
	Assignments     *[]classificationWireAssignment `json:"assignments"`
	Provider        *string                         `json:"provider"`
	Model           *string                         `json:"model"`
	Usage           *map[string]*int64              `json:"usage"`
	ChunksCompleted *int                            `json:"chunks_completed"`
	ChunksTotal     *int                            `json:"chunks_total"`
}
type classificationWireResponse struct {
	TenantID     *string                     `json:"tenant_id"`
	JobID        *string                     `json:"job_id"`
	TreeID       *uuid.UUID                  `json:"tree_id"`
	TreeRevision *int64                      `json:"tree_revision"`
	Context      *classificationWireContext  `json:"context"`
	Records      *[]classificationWireRecord `json:"records"`
}

func readClassificationResponse(raw []byte, input models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse, error) {
	var wire classificationWireResponse
	if json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(false)) != nil {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	if wire.TenantID == nil || *wire.TenantID != input.TenantID || wire.JobID == nil || *wire.JobID != input.JobID ||
		wire.TreeID == nil || *wire.TreeID != input.TreeID || wire.TreeRevision == nil || *wire.TreeRevision != input.TreeRevision ||
		wire.Context == nil ||
		wire.Context.Revision == nil ||
		*wire.Context.Revision != input.Context.Revision ||
		len(wire.Context.GraphID) == 0 ||
		wire.Records == nil || len(*wire.Records) != len(input.Records) {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	var graphID *string
	if json.Unmarshal(wire.Context.GraphID, &graphID) != nil || !classificationGraphIDsEqual(graphID, input.Context.GraphID) {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	byID := make(map[uuid.UUID]models.TaxonomyClassifyRecord, len(input.Records))
	for _, record := range input.Records {
		byID[record.ID] = record
	}

	topics := make(map[uuid.UUID]*uuid.UUID, len(input.Topics))
	for _, topic := range input.Topics {
		topics[topic.ID] = topic.ParentID
	}

	output := &models.TaxonomyClassifyResponse{
		TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
		Context: models.TaxonomyClassifyAppliedContext{
			GraphID:  graphID,
			Revision: input.Context.Revision,
		},
		Records: make([]models.TaxonomyClassifyRecordResult,
			0,
			len(input.Records)),
	}
	for _, record := range *wire.Records {
		if record.ID == nil {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		source, found := byID[*record.ID]
		if !found {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		delete(byID, *record.ID)

		result, err := validateClassificationRecord(record, source, topics)
		if err != nil {
			return nil, err
		}

		output.Records = append(output.Records, *result)
	}

	return output, nil
}

func classificationGraphIDsEqual(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func validateClassificationRecord(wire classificationWireRecord,
	source models.TaxonomyClassifyRecord,
	topics map[uuid.UUID]*uuid.UUID) (*models.TaxonomyClassifyRecordResult,
	error,
) {
	if wire.SourceHash == nil ||
		*wire.SourceHash != source.SourceHash ||
		wire.Status == nil ||
		wire.Assignments == nil ||
		wire.Provider == nil ||
		wire.Model == nil ||
		wire.Usage == nil {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	if len(*wire.Provider) > models.TaxonomyClassifyMetadataBytes ||
		len(*wire.Model) > models.TaxonomyClassifyMetadataBytes ||
		len(*wire.Usage) > models.TaxonomyClassifyUsageDimensions {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	if !classificationCompletionValid(wire) {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	usage := make(map[string]int64, len(*wire.Usage))
	for key, count := range *wire.Usage {
		if !classificationUsageKeyValid(key) || count == nil || *count < 0 || *count > models.TaxonomyClassifyUsageMaxCount {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		usage[key] = *count
	}

	assignments, err := validateClassificationEvidence(*wire.Assignments, source.Text, topics)
	if err != nil {
		return nil, err
	}

	return &models.TaxonomyClassifyRecordResult{
		ID: source.ID, SourceHash: source.SourceHash, Status: *wire.Status, Reason: wire.Reason,
		Assignments:     assignments,
		Provider:        *wire.Provider,
		Model:           *wire.Model,
		Usage:           usage,
		ChunksCompleted: wire.ChunksCompleted,
		ChunksTotal:     wire.ChunksTotal,
	}, nil
}

func classificationCompletionValid(wire classificationWireRecord) bool {
	if (wire.ChunksCompleted == nil) != (wire.ChunksTotal == nil) {
		return false
	}

	if wire.ChunksCompleted != nil &&
		(*wire.ChunksCompleted < 0 ||
			*wire.ChunksTotal < 1 ||
			*wire.ChunksCompleted > *wire.ChunksTotal) {
		return false
	}

	if *wire.Status == models.TaxonomyClassifyCompleted {
		return wire.Reason == nil &&
			wire.ChunksCompleted != nil &&
			*wire.ChunksCompleted == *wire.ChunksTotal &&
			strings.TrimSpace(*wire.Provider) != "" &&
			strings.TrimSpace(*wire.Model) != ""
	}

	if *wire.Status != models.TaxonomyClassifyFailed &&
		*wire.Status != models.TaxonomyClassifyUnsupported &&
		*wire.Status != models.TaxonomyClassifyIncomplete {
		return false
	}

	if len(*wire.Assignments) != 0 || wire.Reason == nil {
		return false
	}

	switch *wire.Reason {
	case "per_answer_processing_disabled", "context_budget_exceeded", "processing_budget_exhausted", "processing_deadline_exceeded",
		"provider_unavailable",
		"provider_truncated",
		"provider_incomplete",
		"invalid_output",
		"output_over_limit",
		"invalid_topic",
		"invalid_evidence",
		"redacted_evidence":
		return true
	default:
		return false
	}
}

func classificationUsageKeyValid(value string) bool {
	if len(value) == 0 || len(value) > models.TaxonomyClassifyUsageKeyBytes {
		return false
	}

	for _, c := range value {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func validateClassificationEvidence(wire []classificationWireAssignment,
	text string,
	topics map[uuid.UUID]*uuid.UUID) ([]models.TaxonomyClassifyAssignment,
	error,
) {
	if len(wire) > len(topics) {
		return nil, ErrTaxonomyClassificationInvalidResponse
	}

	runes := []rune(text)
	seenTopics := make(map[uuid.UUID]struct{}, len(wire))

	result := make([]models.TaxonomyClassifyAssignment, 0, len(wire))
	for _, assignment := range wire {
		if assignment.TopicID == nil || assignment.Evidence == nil || len(*assignment.Evidence) == 0 {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		if _, known := topics[*assignment.TopicID]; !known {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		if _, duplicate := seenTopics[*assignment.TopicID]; duplicate {
			return nil, ErrTaxonomyClassificationInvalidResponse
		}

		seenTopics[*assignment.TopicID] = struct{}{}
		seenSpans := make(map[[2]int]struct{}, len(*assignment.Evidence))

		evidence := make([]models.TaxonomyAssignmentEvidence, 0, len(*assignment.Evidence))
		for _, span := range *assignment.Evidence {
			if span.Start == nil || span.End == nil || *span.Start < 0 || *span.End <= *span.Start || *span.End > len(runes) {
				return nil, ErrTaxonomyClassificationInvalidResponse
			}

			if strings.TrimSpace(string(runes[*span.Start:*span.End])) == "" {
				return nil, ErrTaxonomyClassificationInvalidResponse
			}

			key := [2]int{*span.Start, *span.End}
			if _, duplicate := seenSpans[key]; duplicate {
				return nil, ErrTaxonomyClassificationInvalidResponse
			}

			seenSpans[key] = struct{}{}

			evidence = append(evidence, models.TaxonomyAssignmentEvidence{Start: *span.Start, End: *span.End})
		}

		result = append(result, models.TaxonomyClassifyAssignment{TopicID: *assignment.TopicID, Evidence: evidence})
	}

	for id := range seenTopics {
		for parent := topics[id]; parent != nil; parent = topics[*parent] {
			if _, redundant := seenTopics[*parent]; redundant {
				return nil, ErrTaxonomyClassificationInvalidResponse
			}
		}
	}

	return result, nil
}
