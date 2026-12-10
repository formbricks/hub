package tests

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func finishPreservationRefresh(t *testing.T, fixture classificationJobFixture, revision int64, topic uuid.UUID, model string) {
	t.Helper()
	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: revision,
		MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	fixture.job = job
	finishDiscoveryWithoutAdditions(t, fixture)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		output := completedClassification(input, fixture)
		for index := range output.Records {
			output.Records[index].Assignments[0].TopicID = topic
			output.Records[index].Model = model
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
}

func seedPreservedAssignment(t *testing.T, fixture classificationJobFixture, topic uuid.UUID) {
	t.Helper()
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1,$2::varchar(255),fr.id,$4,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE fr.tenant_id=$2 AND fr.id=$3`, fixture.tree.runID, fixture.tenant, fixture.record, topic)
	require.NoError(t, err)
}

func TestRefreshReplacesObsoleteSameTopicSourceButKeepsCurrentEvidence(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "same-topic-source")
	fixture.record = insertIncomingRecord(t, fixture)
	seedPreservedAssignment(t, fixture, fixture.tree.leafID)
	before, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, before.Assignments, 1)
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='Updated product access feedback'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.record)
	require.NoError(t, err)
	hidden, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Empty(t, hidden.Assignments)

	finishPreservationRefresh(t, fixture, 1, fixture.tree.leafID, "first-compute")
	current, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, current.Assignments, 1, "a completed new source must replace the obsolete hash-specific link")
	require.NotEqual(t, before.Assignments[0].SourceHash, current.Assignments[0].SourceHash)
	require.Equal(t, "verified", current.Assignments[0].Provenance)
	finishPreservationRefresh(t, fixture, 1, fixture.tree.leafID, "later-compute")
	repeated, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, current.Assignments, repeated.Assignments, "unchanged-source Refresh retains established provenance and evidence")
}

func TestRefreshKeepsSurvivingCompatibilityFallbackBeforeAddingLowerID(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "selected-topic-fallback")
	fixture.record = insertIncomingRecord(t, fixture)
	lower, removed, fallback := uuid.New(), uuid.New(), uuid.New()
	lower[0], removed[0], fallback[0] = 0, 128, 255
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_nodes(id,run_id,parent_id,node_type,label,level)
 VALUES($1,$4,$5,'branch','New secondary',1),($2,$4,$5,'branch','Removed choice',1),($3,$4,$5,'branch','Surviving choice',1)`,
		lower, removed, fallback, fixture.tree.runID, fixture.tree.rootID)
	require.NoError(t, err)
	seedPreservedAssignment(t, fixture, removed)
	seedPreservedAssignment(t, fixture, fallback)
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_runs SET assignments_adopted_at=NOW() WHERE id=$1`, fixture.tree.runID)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_record_selections(run_id,tenant_id,feedback_record_id,topic_id)
 VALUES($1,$2,$3,$4)`, fixture.tree.runID, fixture.tenant, fixture.record, removed)
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodDelete, fixture.harness.server.URL+"/v1/taxonomy/topics/"+removed.String(),
		fixture.harness.apiKey, map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1, "mutation_id": uuid.New(),
		}, http.StatusOK, nil)

	readSelection := func() uuid.UUID {
		var singular models.FeedbackRecordTaxonomyResponse
		requestTaxonomyJSON(t.Context(), t, http.MethodGet, taxonomyURL(fixture.harness.server.URL,
			"/v1/feedback-records/"+fixture.record.String()+"/taxonomy", url.Values{"tenant_id": {fixture.tenant}}),
			fixture.harness.apiKey, nil, http.StatusOK, &singular)
		require.NotEmpty(t, singular.Path)

		return singular.Path[len(singular.Path)-1].ID
	}
	require.Equal(t, fallback, readSelection())

	var retained uuid.UUID
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT topic_id FROM taxonomy_record_selections
 WHERE run_id=$1 AND feedback_record_id=$2`, fixture.tree.runID, fixture.record).Scan(&retained))
	require.Equal(t, removed, retained, "the stored selection is invalid while a visible fallback survives")
	finishPreservationRefresh(t, fixture, 2, lower, "new-secondary")
	require.Equal(t, fallback, readSelection(), "a surviving fallback already shown to consumers remains selected after Refresh")
	plural, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, plural.Assignments, 2)
}
