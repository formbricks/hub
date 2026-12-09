package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverAdmitsAFreshPrivateSnapshotAndKeepsTheLiveTree(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "start-over-admission")
	for range 3 {
		insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	}

	input := models.CreateTaxonomyDraftInput{
		Request: models.CreateTaxonomyDraftRequest{
			TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1,
			ActorID: "fixture-owner", MutationID: uuid.New(),
		}, MinimumAnswerCount: 3,
	}
	draft, err := fixture.jobs.CreateDraft(t.Context(), input)
	require.NoError(t, err)
	require.NotNil(t, draft)
	require.Equal(t, "building", draft.State)
	require.Equal(t, fixture.tree.runID, draft.BaseRunID)
	require.NotEqual(t, fixture.tree.runID, draft.RunID)
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, draft.JobID)
	require.NoError(t, err)
	require.Equal(t, "draft", job.Kind)
	require.Equal(t, draft.RunID, job.RunID)
	require.EqualValues(t, 3, job.RecordCount)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.rootID, live.TreeID)
	_, err = fixture.harness.repo.GetTree(t.Context(), draft.RunID, fixture.tenant)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	retried, err := fixture.jobs.CreateDraft(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, draft.ID, retried.ID)
	require.Equal(t, draft.JobID, retried.JobID)
}

type startOverFixture struct {
	classificationJobFixture

	input   models.CreateTaxonomyDraftInput
	draft   *models.TaxonomyDraft
	topicID uuid.UUID
	client  *service.TaxonomyClient
}

func newStartOverFixture(t *testing.T, name string) startOverFixture {
	t.Helper()
	fixture := newLiveClassificationFixture(t, name)
	setTaxonomyAutomation(t, fixture, true)

	for range 3 {
		fixture.records = append(fixture.records, insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		}))
	}

	input := models.CreateTaxonomyDraftInput{Request: models.CreateTaxonomyDraftRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "fixture-owner", MutationID: uuid.New(),
	}, MinimumAnswerCount: 3}
	draft, err := fixture.jobs.CreateDraft(t.Context(), input)
	require.NoError(t, err)

	topicID := uuid.New()

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var dispatched models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&dispatched)) {
				return
			}

			assert.Empty(t, dispatched.Topics, "Start over does not inherit the live vocabulary")
			output := completedDiscovery(dispatched)

			support := make([]models.TaxonomyDiscoverySupport, 0, 3)
			for _, record := range dispatched.Records {
				support = append(support, models.TaxonomyDiscoverySupport{
					RecordID: record.ID, SourceHash: record.SourceHash,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				})
			}

			output.Candidates = []models.TaxonomyDiscoveryCandidate{{ID: topicID, Label: "Sign-in experience", Support: support}}
			assert.NoError(t, json.NewEncoder(writer).Encode(output))

			return
		}

		var dispatched models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&dispatched)) {
			return
		}

		output := completedClassification(dispatched, fixture)
		for index := range output.Records {
			output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{{
				TopicID:  topicID,
				Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			}}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))

	return startOverFixture{classificationJobFixture: fixture, input: input, draft: draft, topicID: topicID, client: client}
}

func newReadyStartOverFixture(t *testing.T, name string) startOverFixture {
	t.Helper()

	fixture := newStartOverFixture(t, name)
	for range 2 {
		_, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
			ProcessBatch(t.Context(), fixture.tenant, fixture.draft.JobID)
		require.NoError(t, err)
	}

	return fixture
}

func TestStartOverCompletesItsPrivateDraftWithoutPublishingOrConsumingLiveReceipts(t *testing.T) {
	readyFixture := newReadyStartOverFixture(t, "start-over-private-ready")
	fixture, input, draft, topicID := readyFixture.classificationJobFixture, readyFixture.input, readyFixture.draft, readyFixture.topicID
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, draft.JobID)
	require.NoError(t, err)
	require.Equal(t, "completed", job.State)
	ready, err := fixture.jobs.CreateDraft(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, "ready", ready.State)
	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, draft.ID)
	require.NoError(t, err)
	require.Equal(t, draft.ID, review.Draft.ID)
	require.Equal(t, "completed", review.Job.State)
	require.NotNil(t, review.Tree)
	require.Equal(t, draft.RunID, review.Tree.Run.ID)
	require.Len(t, review.Tree.Root.Children, 1)
	require.Equal(t, topicID, review.Tree.Root.Children[0].ID)
	_, err = fixture.jobs.GetDraftReview(t.Context(), "foreign-dataset", draft.ID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)

	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.rootID, live.TreeID)
	_, err = fixture.harness.repo.GetTree(t.Context(), draft.RunID, fixture.tenant)
	require.ErrorIs(t, err, huberrors.ErrNotFound)

	for _, record := range fixture.records {
		assignment, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Empty(t, assignment.Assignments)
	}
	// Knowing private IDs must not expose a draft through ordinary tree/history/drilldown APIs.
	_, err = fixture.harness.repo.CountNodeRecords(t.Context(), draft.RunID, fixture.tenant)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	_, _, err = fixture.harness.repo.ListNodeRecords(t.Context(), topicID, fixture.tenant, 10)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		fixture.harness.server.URL+"/v1/taxonomy/runs/"+draft.RunID.String()+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusNotFound, nil)
	history, err := fixture.harness.repo.ListRuns(t.Context(), models.ListTaxonomyRunsFilters{TenantID: fixture.tenant})
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, fixture.tree.runID, history[0].ID)
	// The live worker can still admit the originals after private draft completion.
	incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, incoming)
	require.EqualValues(t, 3, incoming.RecordCount)
	require.Equal(t, fixture.tree.runID, incoming.RunID)
	// Erasing a supporting original after generation must hide its now-unsupported private topic.
	_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
		fixture.tenant, fixture.records[0])
	require.NoError(t, err)
	erasedReview, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, draft.ID)
	require.NoError(t, err)
	require.True(t, erasedReview.RequiresRebuild)
	require.Nil(t, erasedReview.Tree)
	_, err = fixture.jobs.ApplyDraft(t.Context(), draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
	})
	require.ErrorIs(t, err, huberrors.ErrConflict)
}
