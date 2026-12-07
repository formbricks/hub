package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func completedClassification(input models.TaxonomyClassifyRequest, fixture classificationJobFixture) models.TaxonomyClassifyResponse {
	chunks := 1

	output := models.TaxonomyClassifyResponse{
		TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
		Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
		Records: []models.TaxonomyClassifyRecordResult{},
	}
	for _, record := range input.Records {
		output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
			ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyCompleted,
			Assignments: []models.TaxonomyClassifyAssignment{{
				TopicID:  fixture.tree.leafID,
				Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			}},
			Provider: "test-provider", Model: "test-model", Usage: map[string]int64{}, ChunksCompleted: &chunks, ChunksTotal: &chunks,
		})
	}

	return output
}

func TestTaxonomyRefreshRejectsChangesDuringCompute(t *testing.T) {
	for _, change := range []string{"original", "question", "translation", "tree", "legacy_rename", "applied_context"} {
		t.Run(change, func(t *testing.T) {
			fixture := newClassificationJobFixture(t, "stale-"+change)
			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				switch change {
				case "original", "question", "translation":
					column := map[string]string{"original": "value_text", "question": "field_label", "translation": "value_text_translated"}[change]
					_, err := fixture.harness.db.Exec(request.Context(), "UPDATE feedback_records SET "+column+"='Changed' WHERE tenant_id=$1 AND id=$2",
						fixture.tenant, fixture.record)
					assert.NoError(t, err)
				case "tree":
					_, err := fixture.harness.db.Exec(request.Context(), `UPDATE taxonomy_runs SET curation_revision=2 WHERE tenant_id=$1 AND id=$2`,
						fixture.tenant, fixture.tree.runID)
					assert.NoError(t, err)
				case "legacy_rename":
					// Previous replicas do not know the new curation revision column.
					_, err := fixture.harness.db.Exec(request.Context(), `UPDATE taxonomy_nodes SET label='Renamed by old replica'
 WHERE run_id=$1 AND id=$2`, fixture.tree.runID, fixture.tree.leafID)
					assert.NoError(t, err)
				case "applied_context":
					_, err := fixture.harness.repo.ApplyContext(request.Context(), models.ApplyTaxonomyContextRequest{
						TenantID: fixture.tenant, ConfigurationRevision: 1, GraphID: "business-context", GraphRevision: 1,
						Document: models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}},
					})
					assert.NoError(t, err)
				}

				assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
			}))
			finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "stale", status.State)
			assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
			require.NoError(t, err)
			require.Empty(t, assignments.Assignments, "a stale result cannot become a live match")
			require.NotEqual(t, "unmatched", assignments.Status)
		})
	}
}

func TestTaxonomyWorkerRejectsForeignJobBeforeCompute(t *testing.T) {
	owner := newClassificationJobFixture(t, "owned-job")
	foreign := newClassificationJobFixture(t, "foreign-job")
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		t.Error("foreign job reached compute")
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	_, err := service.NewTaxonomyClassificationJobs(owner.jobs, client).ProcessBatch(t.Context(), foreign.tenant, owner.job.ID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	status, err := owner.jobs.GetJob(t.Context(), owner.tenant, owner.job.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", status.State)
}

func TestTaxonomyRefreshEligibilityChangeBeforeComputeBecomesStale(t *testing.T) {
	fixture := newClassificationJobFixture(t, "eligibility-changed")
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET
 metadata='{"question_type":"matrix"}'::jsonb WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.record)
	require.NoError(t, err)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		t.Error("ineligible original reached compute")
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
}

func TestTaxonomyRefreshErasedOriginalCannotBeResurrected(t *testing.T) {
	fixture := newClassificationJobFixture(t, "erased-original")
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		_, err := fixture.harness.db.Exec(request.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
			fixture.tenant, fixture.record)
		assert.NoError(t, err)
		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Equal(t, int64(0), status.CompletedCount)
	require.Equal(t, int64(1), status.ExcludedCount, "erasure remains visible in the finite snapshot totals")
	_, err = fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.Error(t, err, "publication must not recreate an erased original")
}
