package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

type finalizationContextRepository struct {
	TaxonomyClassificationJobRepository

	t       *testing.T
	called  bool
	failure error
}

func (r *finalizationContextRepository) ClaimDiscoveryBatch(context.Context, string, uuid.UUID) (*models.TaxonomyDiscoveryBatch, error) {
	return nil, nil
}

func (r *finalizationContextRepository) ClaimClassificationBatch(context.Context, string,
	uuid.UUID,
) (*models.TaxonomyClassificationBatch, error) {
	return &models.TaxonomyClassificationBatch{}, nil
}

func (r *finalizationContextRepository) CheckpointClassificationBatch(ctx context.Context,
	_ models.TaxonomyClassificationBatch, _ []models.TaxonomyClassifyRecordResult,
) (bool, error) {
	deadline, ok := ctx.Deadline()
	require.True(r.t, ok)
	require.LessOrEqual(r.t, time.Until(deadline), 30*time.Second)

	return false, nil
}

func (r *finalizationContextRepository) FinalizeClassificationJob(ctx context.Context, _ string, _ uuid.UUID) (bool, error) {
	r.called = true
	deadline, ok := ctx.Deadline()
	require.True(r.t, ok)
	require.Greater(r.t, time.Until(deadline), time.Minute, "publication must retain the original worker window")

	return r.failure == nil, r.failure
}

type finalizationCompute struct{ TaxonomyComputeClient }

func (finalizationCompute) ClassifyAnswers(context.Context, models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse, error) {
	return &models.TaxonomyClassifyResponse{}, nil
}

func TestClassificationFinalizationHasIndependentWorkerDeadline(t *testing.T) {
	for _, timedOut := range []bool{false, true} {
		repo := &finalizationContextRepository{t: t}
		if timedOut {
			repo.failure = context.DeadlineExceeded
		}

		jobs := NewTaxonomyClassificationJobs(repo, finalizationCompute{}, func(context.Context, string) (bool, error) { return true, nil })
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		finished, err := jobs.ProcessBatch(ctx, "tenant", uuid.New())

		cancel()
		require.True(t, repo.called)

		if timedOut {
			require.False(t, finished)
			require.ErrorIs(t, err, huberrors.ErrConflict, "a publication deadline must yield without spending a River attempt")
		} else {
			require.NoError(t, err)
			require.True(t, finished)
		}
	}
}
