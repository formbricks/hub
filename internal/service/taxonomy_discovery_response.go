package service

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/formbricks/hub/internal/models"
)

type discoveryWireSupport struct {
	RecordID   *uuid.UUID                    `json:"record_id"`
	SourceHash *string                       `json:"source_hash"`
	Evidence   *[]classificationWireEvidence `json:"evidence"`
}
type discoveryWireCandidate struct {
	ID       *uuid.UUID              `json:"id"`
	ParentID jsontext.Value          `json:"parent_id"`
	Label    *string                 `json:"label"`
	Support  *[]discoveryWireSupport `json:"support"`
}
type discoveryWireResponse struct {
	TenantID           *string                        `json:"tenant_id"`
	JobID              *string                        `json:"job_id"`
	TreeID             *uuid.UUID                     `json:"tree_id"`
	TreeRevision       *int64                         `json:"tree_revision"`
	Context            *classificationWireContext     `json:"context"`
	Status             *models.TaxonomyClassifyStatus `json:"status"`
	Reason             *string                        `json:"reason"`
	Candidates         *[]discoveryWireCandidate      `json:"candidates"`
	WithheldCandidates *int                           `json:"withheld_candidates"`
	RecordsExamined    *int                           `json:"records_examined"`
	Provider           *string                        `json:"provider"`
	Model              *string                        `json:"model"`
	Usage              *map[string]*int64             `json:"usage"`
}

func readDiscoveryResponse(ctx context.Context, raw []byte,
	input models.TaxonomyDiscoverRequest,
) (*models.TaxonomyDiscoverResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	validator := &taxonomyEvidenceValidator{}

	var wire discoveryWireResponse
	if json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(false)) != nil ||
		wire.TenantID == nil || *wire.TenantID != input.TenantID || wire.JobID == nil || *wire.JobID != input.JobID ||
		wire.TreeID == nil || *wire.TreeID != input.TreeID || wire.TreeRevision == nil || *wire.TreeRevision != input.TreeRevision ||
		wire.Context == nil || wire.Context.Revision == nil || *wire.Context.Revision != input.Context.Revision ||
		len(wire.Context.GraphID) == 0 || wire.Status == nil || wire.Candidates == nil ||
		wire.WithheldCandidates == nil || *wire.WithheldCandidates < 0 ||
		*wire.WithheldCandidates > models.TaxonomyDiscoveryCandidateLimit || wire.RecordsExamined == nil ||
		len(*wire.Candidates) > models.TaxonomyDiscoveryCandidateLimit-*wire.WithheldCandidates {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	var graphID *string
	if json.Unmarshal(wire.Context.GraphID, &graphID) != nil || !classificationGraphIDsEqual(graphID, input.Context.GraphID) {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	usage, err := readComputeProvenance(wire.Provider, wire.Model, wire.Usage)
	if err != nil {
		return nil, err
	}

	if *wire.Status == models.TaxonomyClassifyCompleted {
		if wire.Reason != nil || *wire.RecordsExamined != len(input.Records) ||
			strings.TrimSpace(*wire.Provider) == "" || strings.TrimSpace(*wire.Model) == "" {
			return nil, ErrTaxonomyComputeInvalidResponse
		}
	} else if !computeFailureValid(*wire.Status, wire.Reason) || len(*wire.Candidates) != 0 ||
		*wire.RecordsExamined != 0 || *wire.WithheldCandidates != 0 {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	candidates, err := readDiscoveryCandidates(ctx, *wire.Candidates, input, validator)
	if err != nil {
		return nil, err
	}

	return &models.TaxonomyDiscoverResponse{
		TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
		Context: models.TaxonomyClassifyAppliedContext{GraphID: graphID, Revision: input.Context.Revision},
		Status:  *wire.Status, Reason: wire.Reason, Candidates: candidates,
		WithheldCandidates: *wire.WithheldCandidates, RecordsExamined: *wire.RecordsExamined,
		Provider: *wire.Provider, Model: *wire.Model, Usage: usage,
	}, nil
}

func discoveryMeaningKey(label string) string {
	return strings.Join(strings.Fields(cases.Fold().String(norm.NFKC.String(label))), " ")
}

func readDiscoveryCandidates(ctx context.Context, wire []discoveryWireCandidate,
	input models.TaxonomyDiscoverRequest, validator *taxonomyEvidenceValidator,
) ([]models.TaxonomyDiscoveryCandidate, error) {
	blocked := make(map[string]struct{})
	identities := map[uuid.UUID]struct{}{input.TreeID: {}}

	topics := append([]models.TaxonomyClassifyTopic{}, input.Topics...)
	for _, topic := range input.Topics {
		identities[topic.ID] = struct{}{}

		blocked[discoveryMeaningKey(topic.Label)] = struct{}{}
		for _, alias := range topic.Aliases {
			blocked[discoveryMeaningKey(alias)] = struct{}{}
		}
	}

	for _, meaning := range input.ExcludedConcepts {
		blocked[discoveryMeaningKey(meaning)] = struct{}{}
	}

	records := make(map[uuid.UUID]models.TaxonomyClassifyRecord, len(input.Records))
	for _, record := range input.Records {
		records[record.ID] = record
	}

	result := make([]models.TaxonomyDiscoveryCandidate, 0, len(wire))
	for _, candidate := range wire {
		if err := ctx.Err(); err != nil {
			return nil, computeTransportError(err)
		}

		if candidate.ID == nil || *candidate.ID == uuid.Nil || len(candidate.ParentID) == 0 || candidate.Label == nil ||
			candidate.Support == nil || len(*candidate.Support) < models.TaxonomyDiscoveryMinimumSupport ||
			len(*candidate.Support) > len(records) || strings.ContainsRune(*candidate.Label, 0) {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		if _, exists := identities[*candidate.ID]; exists {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		label, labelErr := normalizeTopicLabel(*candidate.Label)
		if labelErr != nil {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		key := discoveryMeaningKey(label)
		if _, exists := blocked[key]; exists {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		identities[*candidate.ID], blocked[key] = struct{}{}, struct{}{}

		var parentID *uuid.UUID
		if json.Unmarshal(candidate.ParentID, &parentID) != nil {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		support, err := readDiscoverySupport(ctx, *candidate.ID, *candidate.Support, records, validator)
		if err != nil {
			return nil, err
		}

		result = append(result, models.TaxonomyDiscoveryCandidate{
			ID: *candidate.ID, ParentID: parentID, Label: label, Support: support,
		})
		topics = append(topics, models.TaxonomyClassifyTopic{ID: *candidate.ID, ParentID: parentID, Label: label})
	}

	remaining := models.TaxonomyClassifyBodyBytes
	if validateClassificationTopics(topics, &remaining) != nil {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	return result, nil
}

func readDiscoverySupport(ctx context.Context, candidateID uuid.UUID, wire []discoveryWireSupport,
	records map[uuid.UUID]models.TaxonomyClassifyRecord, validator *taxonomyEvidenceValidator,
) ([]models.TaxonomyDiscoverySupport, error) {
	result := make([]models.TaxonomyDiscoverySupport, 0, len(wire))

	seen := make(map[uuid.UUID]struct{}, len(wire))
	for _, claim := range wire {
		if claim.RecordID == nil || claim.SourceHash == nil || claim.Evidence == nil {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		source, found := records[*claim.RecordID]
		if !found || source.SourceHash != *claim.SourceHash {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		if _, duplicate := seen[source.ID]; duplicate {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		seen[source.ID] = struct{}{}

		assignments, err := validator.validate(ctx, []classificationWireAssignment{
			{TopicID: &candidateID, Evidence: claim.Evidence},
		}, source.Text, map[uuid.UUID]*uuid.UUID{candidateID: nil})
		if err != nil {
			return nil, err
		}

		result = append(result, models.TaxonomyDiscoverySupport{
			RecordID: source.ID, SourceHash: source.SourceHash, Evidence: assignments[0].Evidence,
		})
	}

	return result, nil
}
