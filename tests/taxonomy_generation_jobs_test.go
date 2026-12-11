package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestInitialGenerationAdmitsTwoHundredOriginalsWithoutEmbeddingsAndFreezesHistory(t *testing.T) {
	harness := setupTaxonomyAPIServer(t, withTaxonomyEmbeddingModel(""))
	scope := uniqueDirectoryTaxonomyScope("durable-initial-originals")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	for range 200 {
		insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 200,
	})
	require.NoError(t, err)
	require.True(t, created, "two hundred originals must admit generation independently of vector readiness")
	require.NotNil(t, job)
	require.NotEqual(t, uuid.Nil, job.TreeID)
	require.Equal(t, "initial", job.Kind)
	require.EqualValues(t, 200, job.RecordCount)
	require.EqualValues(t, 200, job.DiscoveryRecordCount)
	_, err = harness.repo.GetTopics(t.Context(), scope.TenantID)
	require.ErrorIs(t, err, huberrors.ErrNotFound, "the hidden target must not become the live tree before completion")
	_, err = harness.repo.GetTree(t.Context(), job.RunID, scope.TenantID)
	require.ErrorIs(t, err, huberrors.ErrNotFound, "knowing a pending run ID must not reveal its private tree")
	insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
		TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
	})
	repeated, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 200,
	})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, job.ID, repeated.ID)
	require.EqualValues(t, 200, repeated.RecordCount, "a duplicate request cannot widen frozen history")
}
