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

const maxTaxonomyTopicLabelRunes = 2048

func normalizeTopicLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" || strings.ContainsRune(label, 0) || utf8.RuneCountInString(label) > maxTaxonomyTopicLabelRunes {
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
