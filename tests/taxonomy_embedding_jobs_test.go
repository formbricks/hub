package tests

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
)

func TestRankingWriteInQueuesTaxonomyEmbeddingWithoutTreatingRankAsText(t *testing.T) {
	env := newTransactionalEnqueueEnv(t)
	env.providers = []*service.EmbeddingJobBuilder{
		service.NewEmbeddingJobBuilderForInputKind(env.taxModel, env.tenantID, 5, "", 0, nil,
			models.EmbeddingInputKindTaxonomyTranslated),
	}
	client := env.riverClient(t)
	svc := env.service(client, nil)
	rank := 2.0
	record, err := svc.CreateFeedbackRecord(t.Context(), &models.CreateFeedbackRecordRequest{
		SourceType: "formbricks_survey", FieldID: "ranking__other", FieldType: models.FieldTypeNumber,
		ValueNumber: &rank, TenantID: env.tenantID, SubmissionID: uuid.NewString(),
		Metadata: json.RawMessage(`{"question_type":"ranking","answer_origin":"write_in","other_text":"The checkout failed"}`),
	})
	require.NoError(t, err)
	stored, err := svc.GetFeedbackRecord(t.Context(), record.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ValueText)
	require.Equal(t, &rank, stored.ValueNumber)

	jobs, err := client.JobList(t.Context(), river.NewJobListParams().Queues(env.tenantID).First(10))
	require.NoError(t, err)
	require.Len(t, jobs.Jobs, 1)

	var dispatched map[string]any
	require.NoError(t, json.Unmarshal(jobs.Jobs[0].EncodedArgs, &dispatched))
	require.Equal(t, env.tenantID, dispatched["tenant_id"])

	var args service.FeedbackEmbeddingArgs
	require.NoError(t, json.Unmarshal(jobs.Jobs[0].EncodedArgs, &args))
	require.Equal(t, record.ID, args.FeedbackRecordID)
	require.Equal(t, env.taxModel, args.Model)
	require.Equal(t, models.EmbeddingInputKindTaxonomyTranslated, args.InputKind)

	_, err = svc.UpdateFeedbackRecord(t.Context(), record.ID, &models.UpdateFeedbackRecordRequest{
		Metadata: json.RawMessage(`{"question_type":"ranking","answer_origin":"write_in","other_text":"The payment failed"}`),
	})
	require.NoError(t, err)
	updatedJobs, err := client.JobList(t.Context(), river.NewJobListParams().Queues(env.tenantID).First(10))
	require.NoError(t, err)
	require.Len(t, updatedJobs.Jobs, 2, "changing the written content must enqueue a new vector")
}

type taxonomyProvenanceEmbeddingClient struct{ input string }

func (c *taxonomyProvenanceEmbeddingClient) CreateEmbedding(_ context.Context, input string) ([]float32, error) {
	c.input = input

	return unitVector(), nil
}

func (c *taxonomyProvenanceEmbeddingClient) CreateEmbeddingForQuery(ctx context.Context, input string) ([]float32, error) {
	return c.CreateEmbedding(ctx, input)
}

func TestTaxonomyWorkerStoresVectorForWrittenRankingContent(t *testing.T) {
	env := newTransactionalEnqueueEnv(t)
	embeddings := repository.NewEmbeddingsRepository(env.db)
	svc := service.NewFeedbackRecordsService(repository.NewFeedbackRecordsRepository(env.db), embeddings, "", nil, nil, "", 0, "en-US")
	rank := 2.0
	record, err := svc.CreateFeedbackRecord(t.Context(), &models.CreateFeedbackRecordRequest{
		SourceType: "formbricks_survey", FieldID: "ranking__other", FieldType: models.FieldTypeNumber,
		ValueNumber: &rank, TenantID: env.tenantID, SubmissionID: uuid.NewString(),
		Metadata: json.RawMessage(`{"question_type":"ranking","answer_origin":"write_in","other_text":"The checkout failed"}`),
	})
	require.NoError(t, err)

	provider := &taxonomyProvenanceEmbeddingClient{}
	worker := workers.NewFeedbackEmbeddingWorker(svc, provider, "", nil)
	worker.SetTaxonomyOrganizationPolicy(func(context.Context, string) (bool, error) { return true, nil })

	job := &river.Job[service.FeedbackEmbeddingArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 3},
		Args: service.FeedbackEmbeddingArgs{
			FeedbackRecordID: record.ID, Model: env.taxModel, InputKind: models.EmbeddingInputKindTaxonomyTranslated,
		},
	}
	require.NoError(t, worker.Work(t.Context(), job))
	require.Equal(t, "The checkout failed", provider.input)
	vector, err := embeddings.GetEmbeddingByFeedbackRecordAndModel(t.Context(), record.ID, env.taxModel)
	require.NoError(t, err)
	require.InDelta(t, 1, vector[0], 0.0001)

	_, err = svc.UpdateFeedbackRecord(t.Context(), record.ID, &models.UpdateFeedbackRecordRequest{
		Metadata: json.RawMessage(`{"question_type":"ranking","answer_origin":"write_in","other_text":"The payment failed"}`),
	})
	require.NoError(t, err)
	require.NoError(t, worker.Work(t.Context(), job))
	require.Equal(t, "The payment failed", provider.input, "a vector for older metadata cannot count as current")
}

func TestEmbeddingWorkerRejectsAnotherTenantsDispatchedRecord(t *testing.T) {
	env := newTransactionalEnqueueEnv(t)
	embeddings := repository.NewEmbeddingsRepository(env.db)
	svc := service.NewFeedbackRecordsService(repository.NewFeedbackRecordsRepository(env.db), embeddings, "", nil, nil, "", 0, "en-US")
	record, err := svc.CreateFeedbackRecord(t.Context(), env.createRequest("Another tenant's feedback"))
	require.NoError(t, err)

	provider := &taxonomyProvenanceEmbeddingClient{}
	worker := workers.NewFeedbackEmbeddingWorker(svc, provider, "", nil)
	worker.SetTaxonomyOrganizationPolicy(func(context.Context, string) (bool, error) { return true, nil })

	job := &river.Job[service.FeedbackEmbeddingArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 3},
		Args: service.FeedbackEmbeddingArgs{
			FeedbackRecordID: record.ID, TenantID: "different-tenant", Model: env.taxModel,
			InputKind: models.EmbeddingInputKindTaxonomyTranslated,
		},
	}
	require.NoError(t, worker.Work(t.Context(), job))
	require.Empty(t, provider.input, "another tenant's content must never reach the provider")
	_, err = embeddings.GetEmbeddingByFeedbackRecordAndModel(t.Context(), record.ID, env.taxModel)
	require.ErrorIs(t, err, repository.ErrEmbeddingNotFound)

	job.Args.TenantID = env.tenantID
	require.NoError(t, worker.Work(t.Context(), job))
	require.Equal(t, "Another tenant's feedback", provider.input)
	_, err = embeddings.GetEmbeddingByFeedbackRecordAndModel(t.Context(), record.ID, env.taxModel)
	require.NoError(t, err)
}
