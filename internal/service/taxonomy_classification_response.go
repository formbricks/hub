package service

import (
	"context"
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
	TenantID     *string                    `json:"tenant_id"`
	JobID        *string                    `json:"job_id"`
	TreeID       *uuid.UUID                 `json:"tree_id"`
	TreeRevision *int64                     `json:"tree_revision"`
	Context      *classificationWireContext `json:"context"`
	Records      *[]jsontext.Value          `json:"records"`
}

func readClassificationResponse(ctx context.Context, raw []byte,
	input models.TaxonomyClassifyRequest,
) (*models.TaxonomyClassifyResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	validator := &taxonomyEvidenceValidator{}

	var wire classificationWireResponse
	if json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(false)) != nil {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	if wire.TenantID == nil || *wire.TenantID != input.TenantID || wire.JobID == nil || *wire.JobID != input.JobID ||
		wire.TreeID == nil || *wire.TreeID != input.TreeID || wire.TreeRevision == nil || *wire.TreeRevision != input.TreeRevision ||
		wire.Context == nil ||
		wire.Context.Revision == nil ||
		*wire.Context.Revision != input.Context.Revision ||
		len(wire.Context.GraphID) == 0 ||
		wire.Records == nil || len(*wire.Records) != len(input.Records) {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	var graphID *string
	if json.Unmarshal(wire.Context.GraphID, &graphID) != nil || !classificationGraphIDsEqual(graphID, input.Context.GraphID) {
		return nil, ErrTaxonomyComputeInvalidResponse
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
	for _, rawRecord := range *wire.Records {
		// Establish identity separately so malformed output for a known answer cannot poison its peers.
		var identity struct {
			ID *uuid.UUID `json:"id"`
		}
		if json.Unmarshal(rawRecord, &identity, jsontext.AllowInvalidUTF8(false)) != nil || identity.ID == nil {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		var record classificationWireRecord

		decodeErr := json.Unmarshal(rawRecord, &record, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(false))

		source, found := byID[*identity.ID]
		if !found {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		delete(byID, *identity.ID)

		var (
			result *models.TaxonomyClassifyRecordResult
			err    error
		)
		if decodeErr == nil {
			result, err = validateClassificationRecord(ctx, record, source, topics, validator)
		}

		if decodeErr != nil || err != nil {
			if ctx.Err() != nil {
				return nil, computeTransportError(ctx.Err())
			}

			reason := "invalid_output"
			result = &models.TaxonomyClassifyRecordResult{
				ID: source.ID, SourceHash: source.SourceHash,
				Status: models.TaxonomyClassifyFailed, Reason: &reason,
				Assignments: []models.TaxonomyClassifyAssignment{}, Usage: map[string]int64{},
			}
		}

		output.Records = append(output.Records, *result)
	}

	return output, nil
}

func classificationGraphIDsEqual(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func validateClassificationRecord(ctx context.Context, wire classificationWireRecord,
	source models.TaxonomyClassifyRecord,
	topics map[uuid.UUID]*uuid.UUID, validator *taxonomyEvidenceValidator) (*models.TaxonomyClassifyRecordResult,
	error,
) {
	if wire.SourceHash == nil ||
		*wire.SourceHash != source.SourceHash ||
		wire.Status == nil ||
		wire.Assignments == nil ||
		wire.Provider == nil ||
		wire.Model == nil ||
		wire.Usage == nil {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	usage, err := readComputeProvenance(wire.Provider, wire.Model, wire.Usage)
	if err != nil {
		return nil, err
	}

	if !classificationCompletionValid(wire) {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	assignments, err := validator.validate(ctx, *wire.Assignments, source.Text, topics)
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

	return len(*wire.Assignments) == 0 && computeFailureValid(*wire.Status, wire.Reason)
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
