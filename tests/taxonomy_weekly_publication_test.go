package tests

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyWeeklyNoticeAppearsOnlyWithAtomicPublication(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-published-notice")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)

	records := make([]uuid.UUID, 0, 3)
	for range 3 {
		records = append(records, insertIncomingRecord(t, fixture))
	}

	_, err := fixture.harness.repo.ApplyContext(t.Context(), models.ApplyTaxonomyContextRequest{
		TenantID: fixture.tenant, ConfigurationRevision: 1, GraphID: "complete-business-context", GraphRevision: 1,
		Document: models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}},
	})
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context",
		fixture.harness.apiKey, map[string]any{
			"tenant_id": fixture.tenant, "configuration_revision": 2,
			"graph_id": "failed-new-context", "graph_revision": 1,
			"document": map[string]any{"schemaVersion": 2, "sections": []any{}},
		}, http.StatusBadRequest, nil)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash) VALUES($1,$2,$3,$4,'legacy',$5)`,
		fixture.tree.runID, fixture.tenant, records[0], fixture.tree.topicID,
		fmt.Sprintf("%x", sha256.Sum256([]byte("Login was confusing"))))
	require.NoError(t, err)

	job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NotNil(t, job.Context.GraphID)
	require.Equal(t, "complete-business-context", *job.Context.GraphID)
	require.EqualValues(t, 1, job.Context.ConfigurationRevision, "failed synchronization cannot block weekly classification")

	newTopic := uuid.New()
	client, paths := discoveryPublicationClient(t, fixture.tenant, newTopic)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-paths)

	endpoint := taxonomyURL(fixture.harness.server.URL, "/v1/taxonomy/weekly-additions", url.Values{"tenant_id": {fixture.tenant}})

	var notice struct {
		JobID  *uuid.UUID `json:"job_id"`
		Topics []struct {
			ID    uuid.UUID `json:"id"`
			Label string    `json:"label"`
		} `json:"topics"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &notice)
	require.Nil(t, notice.JobID, "staged discovery must never appear in the notice")
	require.Empty(t, notice.Topics)
	finished, err = service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &notice)
	require.NotNil(t, notice.JobID)
	require.Equal(t, job.ID, *notice.JobID)
	require.Len(t, notice.Topics, 1)
	require.Equal(t, newTopic, notice.Topics[0].ID)
	require.Equal(t, "Additional supported theme", notice.Topics[0].Label)

	for index, record := range records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)

		ids := make([]uuid.UUID, 0, len(assignments.Assignments))
		for _, assignment := range assignments.Assignments {
			ids = append(ids, assignment.TopicID)
		}

		if index == 0 {
			require.ElementsMatch(t, []uuid.UUID{fixture.tree.topicID, newTopic}, ids, "weekly work preserves established assignments")
		} else {
			require.Equal(t, []uuid.UUID{newTopic}, ids)
		}
	}

	foreign := taxonomyURL(fixture.harness.server.URL, "/v1/taxonomy/weekly-additions", url.Values{"tenant_id": {"another-dataset"}})
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, foreign, fixture.harness.apiKey, nil, http.StatusOK, &notice)
	require.Nil(t, notice.JobID)
	require.Empty(t, notice.Topics)
}

func TestTaxonomyWeeklyStaleSnapshotDoesNotConsumeDueWeek(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "weekly-stale-retry")
	setTaxonomyAutomation(t, fixture, true)
	ageWeeklyDataset(t, fixture)
	insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch,
		fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(), fixture.harness.apiKey,
		models.RenameTaxonomyTopicRequest{
			TenantID: fixture.tenant, ActorID: "manager",
			ExpectedRevision: 1, MutationID: uuid.New(), Label: "Customer experience",
		}, http.StatusOK, nil)

	var calls atomic.Int64

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
		ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	require.Zero(t, calls.Load(), "a stale snapshot must not spend provider work")
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)

	var next time.Time
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT next_due_at FROM taxonomy_weekly_schedules
 WHERE tenant_id=$1`, fixture.tenant).Scan(&next))
	require.True(t, next.After(time.Now()), "changed snapshots must back off before another provider attempt")
	require.WithinDuration(t, time.Now().Add(time.Minute), next, 5*time.Second,
		"a stale snapshot cannot consume the due week")
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_weekly_schedules
 SET next_due_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	resumed, err := fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	require.NotEqual(t, job.ID, resumed.ID)
	require.EqualValues(t, 2, resumed.TreeRevision, "retry freezes the current curated tree")
}
