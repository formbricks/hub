package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyDiscoveryCapsItsSampleAndClassifiesHistoryOutsideIt(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "discovery-sample-cap")
	ctx := t.Context()
	_, err := fixture.harness.db.Exec(ctx, `INSERT INTO feedback_records
 (tenant_id,source_type,source_id,field_id,field_label,field_type,value_text,submission_id,created_at)
 SELECT $1::varchar(255),'api','sample','feedback','Feedback','text','Sample '||number,'sample-'||number,
 '2026-01-01'::timestamp+number*interval '1 second' FROM generate_series(1,10003) number`, fixture.tenant)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(ctx, `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state)
 SELECT $1::uuid,$2::varchar(255),id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),'completed'
 FROM feedback_records fr WHERE fr.tenant_id=$2`, fixture.tree.runID, fixture.tenant)
	require.NoError(t, err)
	// Every answer except the oldest already has a direct topic: secondary themes stay discoverable.
	_, err = fixture.harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),id,$3::uuid,'legacy',
 encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE fr.tenant_id=$2 AND fr.submission_id<>'sample-1'`,
		fixture.tree.runID, fixture.tenant, fixture.tree.leafID)
	require.NoError(t, err)
	job, err := fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 10003, job.RecordCount)
	require.EqualValues(t, 10000, job.DiscoveryRecordCount)

	seen := make(map[uuid.UUID]struct{}, 10000)

	for batchIndex := range 314 {
		batch, claimErr := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, job.ID)
		require.NoError(t, claimErr)

		if batch == nil {
			break
		}

		require.NotEmpty(t, batch.Request.Records)
		require.LessOrEqual(t, len(batch.Request.Records), 32)

		texts := make([]string, 0, len(batch.Request.Records))
		for _, record := range batch.Request.Records {
			_, duplicate := seen[record.ID]
			require.False(t, duplicate, "a completed discovery checkpoint must not repeat an original")

			seen[record.ID] = struct{}{}
			texts = append(texts, record.Text)
		}

		if batchIndex == 0 {
			require.Contains(t, texts, "Sample 10003", "recent classified answers can contain secondary themes")
			require.Contains(t, texts, "Sample 1", "old completed-unmatched answers receive discovery priority")
		}

		finished, checkpointErr := fixture.jobs.CheckpointDiscoveryBatch(ctx, *batch, models.TaxonomyDiscoverResponse{
			Status: models.TaxonomyClassifyCompleted, RecordsExamined: len(batch.Request.Records),
			Candidates: []models.TaxonomyDiscoveryCandidate{}, Provider: "synthetic-provider", Model: "synthetic-model",
			Usage: map[string]int64{},
		})
		require.NoError(t, checkpointErr)
		require.False(t, finished)
	}

	require.Len(t, seen, 10000)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "classification", status.Phase)
	require.EqualValues(t, 10000, status.DiscoveryCompletedCount)
	require.Zero(t, status.CompletedCount)
	// Observe actual historical dispatch, rather than equating a progress counter with coverage.
	outsideDispatched := false
	for batchIndex := 0; batchIndex < 313 && !outsideDispatched; batchIndex++ {
		batch, claimErr := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, job.ID)
		require.NoError(t, claimErr)
		require.NotNil(t, batch)

		for _, record := range batch.Request.Records {
			if _, inSample := seen[record.ID]; !inSample {
				outsideDispatched = true
			}
		}

		if outsideDispatched {
			break
		}

		chunks := 1

		results := make([]models.TaxonomyClassifyRecordResult, 0, len(batch.Request.Records))
		for _, record := range batch.Request.Records {
			results = append(results, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyCompleted,
				Assignments: []models.TaxonomyClassifyAssignment{}, Provider: "synthetic-provider", Model: "synthetic-model",
				Usage: map[string]int64{}, ChunksCompleted: &chunks, ChunksTotal: &chunks,
			})
		}

		finished, checkpointErr := fixture.jobs.CheckpointClassificationBatch(ctx, *batch, results)
		require.NoError(t, checkpointErr)
		require.False(t, finished)
	}

	require.True(t, outsideDispatched, "the discovery ceiling must never become the classification ceiling")
}
