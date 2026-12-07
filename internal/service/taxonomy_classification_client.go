package service

import (
	"context"

	"github.com/formbricks/hub/internal/models"
)

// ClassifyAnswers calls bounded compute only. The repository owns source guards and publication.
func (c *TaxonomyClient) ClassifyAnswers(ctx context.Context,
	input models.TaxonomyClassifyRequest,
) (*models.TaxonomyClassifyResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	if err := validateClassificationRequest(input); err != nil {
		return nil, err
	}

	raw, err := c.postCompute(ctx, "/v1/classify", input)
	if err != nil {
		return nil, err
	}

	return readClassificationResponse(raw, input)
}
