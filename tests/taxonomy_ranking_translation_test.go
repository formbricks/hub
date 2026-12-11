package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/openai"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
)

func TestRankingOtherEmbeddingDoesNotUseRetainedLabelTranslation(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("ranking-translation-origin")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)

	var record uuid.UUID

	err := harness.db.QueryRow(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_label,field_type,value_number,value_text_translated,tenant_id,submission_id,metadata)
 VALUES('formbricks_survey','ranking','What should improve?','number',1,'A translated canned label',$1,$2,
 '{"question_type":"ranking","answer_origin":"write_in","other_text":"Need help signing in"}'::jsonb)
 RETURNING id`, tenant, uuid.NewString()).Scan(&record)
	require.NoError(t, err)

	observed := make(chan string, 4)
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			Input string `json:"input"`
		}
		if decodeErr := json.NewDecoder(request.Body).Decode(&input); decodeErr != nil {
			t.Errorf("decode provider input: %v", decodeErr)
			writer.WriteHeader(http.StatusBadRequest)

			return
		}

		observed <- input.Input

		writer.Header().Set("Content-Type", "application/json")

		if encodeErr := json.NewEncoder(writer).Encode(map[string]any{
			"object": "list", "model": "test-model",
			"data": []any{map[string]any{"object": "embedding", "index": 0, "embedding": unitVector()}},
		}); encodeErr != nil {
			t.Errorf("encode fixture vector: %v", encodeErr)
		}
	}))
	t.Cleanup(provider.Close)

	embeddings := repository.NewEmbeddingsRepository(harness.db)
	records := service.NewFeedbackRecordsService(
		repository.NewFeedbackRecordsRepository(harness.db), embeddings, "", nil, nil,
		service.EmbeddingsQueueName, 5, "",
	)
	client := openai.NewClient(
		"synthetic-test-key", openai.WithBaseURL(provider.URL+"/v1"), openai.WithModel("test-model"),
		openai.WithDimensions(models.EmbeddingVectorDimensions),
	)
	worker := workers.NewFeedbackEmbeddingWorkerWithOptions(records, client, "", nil, 10*time.Second, nil, nil, 0, nil)
	worker.SetTaxonomyOrganizationPolicy(func(context.Context, string) (bool, error) { return true, nil })

	job := &river.Job[service.FeedbackEmbeddingArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5, CreatedAt: time.Now()},
		Args: service.FeedbackEmbeddingArgs{
			FeedbackRecordID: record, TenantID: tenant, Model: "taxonomy:" + uuid.NewString(),
			InputKind: models.EmbeddingInputKindTaxonomyTranslated,
		},
	}
	require.NoError(t, worker.Work(t.Context(), job))

	select {
	case input := <-observed:
		require.Equal(t, "Question: What should improve?\nAnswer: Need help signing in", input)
	default:
		t.Fatal("the eligible original must reach the embedding provider")
	}
	// A correction to the selected Other text must invalidate the stored vector even when the
	// unrelated translated value_text did not change.
	_, err = harness.db.Exec(t.Context(), `UPDATE feedback_records
 SET metadata=jsonb_set(metadata,'{other_text}','"Delivery was delayed"'::jsonb)
 WHERE id=$1 AND tenant_id=$2`, record, tenant)
	require.NoError(t, err)
	require.NoError(t, worker.Work(t.Context(), job))

	select {
	case input := <-observed:
		require.Equal(t, "Question: What should improve?\nAnswer: Delivery was delayed", input)
	default:
		t.Fatal("changed ranking Other text must reach the provider after freshness checking")
	}

	pending := tenantPendingIDs(t.Context(), t, embeddings, tenant, repository.PendingEmbeddingsFilter{
		Model: job.Args.Model, InputKind: models.EmbeddingInputKindTaxonomyTranslated, RetryBefore: time.Now(),
	})
	require.Empty(t, pending, "operator SQL selection must agree with the completed provider input")
	run, created, err := harness.repo.CreateRunIfAvailable(t.Context(), repository.CreateTaxonomyRunParams{
		ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenant,
		RecordCount: 1, EmbeddingCount: 1,
	})
	require.NoError(t, err)
	require.True(t, created)
	snapshot, err := harness.repo.GetRunInput(t.Context(), run.ID, tenant, job.Args.Model)
	require.NoError(t, err)
	require.Len(t, snapshot.Records, 1)
	require.Equal(t, "Delivery was delayed", snapshot.Records[0].ValueText,
		"legacy compute input must describe the same selected original as its vector")
}

func TestRankingOtherClassificationOmitsUnrelatedTranslation(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "ranking-classify-translation")
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_label,field_type,value_number,value_text_translated,tenant_id,submission_id,metadata)
 VALUES('formbricks_survey','ranking','What should improve?','number',1,'A translated canned label',$1,$2,
 '{"question_type":"ranking","answer_origin":"write_in","other_text":"Login was confusing"}'::jsonb)`, fixture.tenant, uuid.NewString())
	require.NoError(t, err)
	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	observed := make(chan models.TaxonomyClassifyRequest, 1)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if decodeErr := json.NewDecoder(request.Body).Decode(&input); decodeErr != nil {
			t.Errorf("decode classification input: %v", decodeErr)
			writer.WriteHeader(http.StatusBadRequest)

			return
		}

		observed <- input

		if encodeErr := json.NewEncoder(writer).Encode(completedClassification(input, fixture)); encodeErr != nil {
			t.Errorf("encode completed classification: %v", encodeErr)
		}
	}))
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	select {
	case input := <-observed:
		require.Len(t, input.Records, 1)
		require.Equal(t, "Login was confusing", input.Records[0].Text)
		require.Nil(t, input.Records[0].Translation, "a translation of another stored source must not influence classification")
	default:
		t.Fatal("the eligible ranking original must reach classification compute")
	}
}

func TestTranslationEnrichmentDuringComputeKeepsOriginalSnapshotCurrent(t *testing.T) {
	fixture := newClassificationJobFixture(t, "translation-current-snapshot")
	finishDiscoveryWithoutAdditions(t, fixture)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		assert.NoError(t, json.NewDecoder(request.Body).Decode(&input))

		var before, after int64
		assert.NoError(t, fixture.harness.db.QueryRow(request.Context(), `SELECT version FROM taxonomy_classification_source_versions
 WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, fixture.record).Scan(&before))
		_, err := fixture.harness.db.Exec(request.Context(), `UPDATE feedback_records SET value_text_translated='New translation'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.record)
		assert.NoError(t, err)
		assert.NoError(t, fixture.harness.db.QueryRow(request.Context(), `SELECT version FROM taxonomy_classification_source_versions
 WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, fixture.record).Scan(&after))
		assert.Equal(t, before, after)
		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", job.State)
}
