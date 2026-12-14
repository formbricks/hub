package service

import (
	"context"

	"github.com/formbricks/hub/internal/models"
)

// DiscoverTopics calls bounded discovery; Hub owns durable publication and revision guards.
func (c *TaxonomyClient) DiscoverTopics(ctx context.Context,
	input models.TaxonomyDiscoverRequest,
) (*models.TaxonomyDiscoverResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, taxonomyComputeTimeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	if err := validateClassificationRequest(input.TaxonomyClassifyRequest); err != nil {
		return nil, err
	}

	if len(input.ExcludedConcepts) > models.TaxonomyDiscoveryExclusionLimit {
		return nil, ErrTaxonomyComputeInputLimit
	}

	remaining := models.TaxonomyClassifyBodyBytes
	for _, meaning := range input.ExcludedConcepts {
		if err := classificationTextBounds(meaning, models.TaxonomyClassifyLabelCharacters, true, &remaining); err != nil {
			return nil, err
		}
	}

	raw, err := c.postCompute(ctx, "/v1/discover", input)
	if err != nil {
		return nil, err
	}

	return readDiscoveryResponse(ctx, raw, input)
}
