package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// RemoveTopic retires a topic subtree without deleting its feedback records.
func (s *TaxonomyService) RemoveTopic(
	ctx context.Context, topicID uuid.UUID, req models.RemoveTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	if err := normalizeCurationCommand(&req); err != nil {
		return nil, err
	}

	if topicID == uuid.Nil {
		return nil, huberrors.NewValidationError("topic_id", "a nonzero topic UUID is required")
	}

	result, err := s.repo.RemoveTopic(ctx, topicID, req)
	if err != nil {
		return nil, fmt.Errorf("remove curated topic: %w", err)
	}

	return result, nil
}

// MoveTopic moves a whole visible subtree without reclassifying its records.
func (s *TaxonomyService) MoveTopic(
	ctx context.Context, topicID uuid.UUID, req models.MoveTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	if err := normalizeCurationCommand(&req.TaxonomyCurationCommand); err != nil {
		return nil, err
	}

	if topicID == uuid.Nil || req.ParentID == uuid.Nil {
		return nil, huberrors.NewValidationError("parent_id", "nonzero topic and parent UUIDs are required")
	}

	result, err := s.repo.MoveTopic(ctx, topicID, req)
	if err != nil {
		return nil, fmt.Errorf("move curated topic: %w", err)
	}

	return result, nil
}

// MergeTopic keeps the destination ID, combines assignments and preserves the source children.
func (s *TaxonomyService) MergeTopic(
	ctx context.Context, topicID uuid.UUID, req models.MergeTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	if err := normalizeCurationCommand(&req.TaxonomyCurationCommand); err != nil {
		return nil, err
	}

	if topicID == uuid.Nil || req.TargetID == uuid.Nil || topicID == req.TargetID {
		return nil, huberrors.NewValidationError("target_id", "distinct nonzero source and destination topic UUIDs are required")
	}

	result, err := s.repo.MergeTopic(ctx, topicID, req)
	if err != nil {
		return nil, fmt.Errorf("merge curated topics: %w", err)
	}

	return result, nil
}

func normalizeCurationCommand(command *models.TaxonomyCurationCommand) error {
	var err error

	command.TenantID, err = normalizeRequiredTenantIDValue(command.TenantID)
	if err != nil {
		return err
	}

	command.ActorID, err = normalizeRequiredIdentifier("actor_id", command.ActorID)
	if err != nil {
		return err
	}

	if command.ExpectedRevision < 1 {
		return huberrors.NewValidationError("expected_revision", "a positive curation revision is required")
	}

	if command.MutationID == uuid.Nil {
		return huberrors.NewValidationError("mutation_id", "a nonzero mutation UUID is required")
	}

	return nil
}

// AddTopic creates an empty topic without regenerating the existing hierarchy or its assignments.
func (s *TaxonomyService) AddTopic(ctx context.Context, req models.AddTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error) {
	if err := normalizeCurationCommand(&req.TaxonomyCurationCommand); err != nil {
		return nil, err
	}

	if req.ParentID == uuid.Nil {
		return nil, huberrors.NewValidationError("parent_id", "a nonzero parent UUID is required")
	}

	label, err := normalizeTopicLabel(req.Label)
	if err != nil {
		return nil, err
	}

	req.Label = label

	result, err := s.repo.AddTopic(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("add curated topic: %w", err)
	}

	return result, nil
}

func normalizeTopicLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" || strings.ContainsRune(label, 0) || utf8.RuneCountInString(label) > models.MaxTaxonomyTopicLabelRunes {
		return "", huberrors.NewValidationError("label", "label must contain 1 to 2048 characters and no NULL bytes")
	}

	return label, nil
}

// RenameTopic changes current vocabulary while the stable topic ID and existing links survive.
func (s *TaxonomyService) RenameTopic(
	ctx context.Context, topicID uuid.UUID, req models.RenameTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	tenantID, err := normalizeRequiredTenantIDValue(req.TenantID)
	if err != nil {
		return nil, err
	}

	actorID, err := normalizeRequiredIdentifier("actor_id", req.ActorID)
	if err != nil {
		return nil, err
	}

	label, err := normalizeTopicLabel(req.Label)
	if err != nil {
		return nil, err
	}

	if req.ExpectedRevision < 1 {
		return nil, huberrors.NewValidationError("expected_revision", "a positive curation revision is required")
	}

	req.TenantID, req.ActorID, req.Label = tenantID, actorID, label

	result, err := s.repo.RenameTopic(ctx, topicID, req)
	if err != nil {
		return nil, fmt.Errorf("rename curated topic: %w", err)
	}

	return result, nil
}

// GetTopics adopts the active directory tree on read without regenerating or copying its nodes.
func (s *TaxonomyService) GetTopics(ctx context.Context, tenantID string) (*models.TaxonomyTopicsResponse, error) {
	normalized, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	result, err := s.repo.GetTopics(ctx, normalized)
	if err != nil {
		return nil, fmt.Errorf("get curated topics: %w", err)
	}

	return result, nil
}

// GetFeedbackRecordTopicAssignments returns every live direct match with current ancestor paths.
func (s *TaxonomyService) GetFeedbackRecordTopicAssignments(
	ctx context.Context, recordID uuid.UUID, tenantID string,
) (*models.FeedbackRecordTopicAssignmentsResponse, error) {
	tenantID, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	result, err := s.repo.GetFeedbackRecordTopicAssignments(ctx, recordID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("get plural topic assignments: %w", err)
	}

	return result, nil
}
