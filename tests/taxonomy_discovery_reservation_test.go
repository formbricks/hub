package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func reservationCandidate(
	input models.TaxonomyDiscoverRequest, id uuid.UUID, parent *uuid.UUID, label string,
) models.TaxonomyDiscoveryCandidate {
	support := make([]models.TaxonomyDiscoverySupport, 0, 3)
	for _, record := range input.Records[:3] {
		support = append(support, models.TaxonomyDiscoverySupport{
			RecordID: record.ID, SourceHash: record.SourceHash,
			Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
		})
	}

	return models.TaxonomyDiscoveryCandidate{ID: id, ParentID: parent, Label: label, Support: support}
}

func TestDiscoveryPartialReservationPreservesEarlierBatchAndRecovers(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "discovery-reservation-partial-reservation", 35)
	foreign := newClassificationJobFixtureWithRecords(t, "discovery-reservation-foreign-reservation", 3)

	parent, fresh, collision := uuid.New(), uuid.New(), uuid.New()
	if strings.Compare(fresh.String(), collision.String()) > 0 {
		fresh, collision = collision, fresh
	}

	ctx := t.Context()
	_, err := fixture.harness.db.Exec(ctx, `
 INSERT INTO taxonomy_topic_assignments(run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),id,$3::uuid,'legacy',
   encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE tenant_id=$2::varchar(255) AND id=$4::uuid`,
		fixture.tree.runID, fixture.tenant, fixture.tree.leafID, fixture.records[0])
	require.NoError(t, err)

	discoveries, classifications := 0, 0
	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
				return
			}

			discoveries++
			output := completedDiscovery(input)

			switch discoveries {
			case 1:
				assert.Len(t, input.Records, 32)
				output.Candidates = []models.TaxonomyDiscoveryCandidate{reservationCandidate(input, parent, nil, "Additional account theme")}
			case 2:
				assert.Len(t, input.Records, 3)
				output.Candidates = []models.TaxonomyDiscoveryCandidate{
					reservationCandidate(input, fresh, &parent, "Child recovery theme"),
					reservationCandidate(input, collision, nil, "Conflicting private identity"),
				}
			case 3:
				assert.Len(t, input.Records, 3)
				output.Candidates = []models.TaxonomyDiscoveryCandidate{reservationCandidate(input, fresh, &parent, "Child recovery theme")}
			default:
				t.Error("unexpected discovery retry")
			}

			assert.NoError(t, json.NewEncoder(w).Encode(output))

			return
		}

		assert.Equal(t, "/v1/classify", r.URL.Path)

		classifications++

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}

		assert.EqualValues(t, 2, input.TreeRevision)

		output := completedClassification(input, fixture)
		for i := range output.Records {
			output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{{
				TopicID: fresh, Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			}}
		}

		assert.NoError(t, json.NewEncoder(w).Encode(output))
	}))
	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
	finished, err := worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	foreignClient, foreignPaths := discoveryPublicationClient(t, foreign.tenant, collision)
	finished, err = service.NewTaxonomyClassificationJobs(foreign.jobs, foreignClient).ProcessBatch(ctx, foreign.tenant, foreign.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-foreignPaths)

	finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	var parentPresent, freshPresent, foreignPresent bool

	err = fixture.harness.db.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM taxonomy_discovery_candidates WHERE job_id=$1 AND id=$2),
 EXISTS(SELECT 1 FROM taxonomy_discovery_candidates WHERE id=$3),
 EXISTS(SELECT 1 FROM taxonomy_discovery_candidates WHERE job_id=$4 AND id=$5)`,
		fixture.job.ID, parent, fresh, foreign.job.ID, collision).Scan(&parentPresent, &freshPresent, &foreignPresent)
	require.NoError(t, err)
	require.True(t, parentPresent, "earlier batch reservation must survive failed later batch")
	require.False(t, freshPresent, "partially reserved fresh UUID must be released")
	require.True(t, foreignPresent, "conflicting foreign reservation must survive")

	var (
		receiptReason              string
		ownSupport, foreignSupport int
	)

	err = fixture.harness.db.QueryRow(ctx, `
 SELECT reason FROM taxonomy_discovery_batches WHERE job_id=$1 AND status='failed'`, fixture.job.ID).Scan(&receiptReason)
	require.NoError(t, err)
	require.Equal(t, "invalid_output", receiptReason)

	err = fixture.harness.db.QueryRow(ctx,
		`SELECT count(*) FROM taxonomy_discovery_support WHERE job_id=$1`, fixture.job.ID).Scan(&ownSupport)
	require.NoError(t, err)
	require.Equal(t, 3, ownSupport)

	err = foreign.harness.db.QueryRow(ctx,
		`SELECT count(*) FROM taxonomy_discovery_support WHERE job_id=$1`, foreign.job.ID).Scan(&foreignSupport)
	require.NoError(t, err)
	require.Equal(t, 3, foreignSupport)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "discovery", status.Phase)
	require.EqualValues(t, 32, status.DiscoveryCompletedCount)
	require.EqualValues(t, 1, status.DiscoveryCandidateCount)
	require.Zero(t, classifications)

	finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	status, err = fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "classification", status.Phase)
	require.EqualValues(t, 35, status.DiscoveryCompletedCount)
	require.EqualValues(t, 2, status.DiscoveryCandidateCount)

	before, err := fixture.harness.repo.GetTopics(ctx, fixture.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, before.Revision)

	for batch := range 2 {
		finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, batch == 1, finished)
	}

	after, err := fixture.harness.repo.GetTopics(ctx, fixture.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 2, after.Revision)
	require.Len(t, after.Root.Children, 2)

	for i, record := range fixture.records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, fixture.tenant)
		require.NoError(t, readErr)

		count := 1
		if i == 0 {
			count = 2
		}

		require.Len(t, assignments.Assignments, count)

		ids := make([]uuid.UUID, 0, count)
		for _, assignment := range assignments.Assignments {
			ids = append(ids, assignment.TopicID)
		}

		require.Contains(t, ids, fresh)

		if i == 0 {
			require.Contains(t, ids, fixture.tree.leafID)
		}
	}

	var publishedVerified int

	err = fixture.harness.db.QueryRow(ctx, `SELECT count(*) FROM taxonomy_topic_assignments
 WHERE run_id=$1 AND provenance='verified' AND matched_tree_revision=2 AND topic_id=$2`,
		fixture.tree.runID, fresh).Scan(&publishedVerified)
	require.NoError(t, err)
	require.Equal(t, 35, publishedVerified)

	untouched, err := foreign.harness.repo.GetTopics(ctx, foreign.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, untouched.Revision)
	require.Empty(t, foreignPaths)
	t.Log("Partial collision preserves prior and foreign support, then retries and publishes one revision for 35 originals.")
}

func TestDiscoveryConcurrentReservationsHaveOneCompleteWinner(t *testing.T) {
	first := newClassificationJobFixtureWithRecords(t, "discovery-reservation-concurrent-first", 3)
	second := newClassificationJobFixtureWithRecords(t, "discovery-reservation-concurrent-second", 3)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	paymentID, accessID := uuid.New(), uuid.New()
	arrivals := make(chan struct{}, 2)
	gate := make(chan struct{})
	makeClient := func(reverse bool) *service.TaxonomyClient {
		return classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !assert.Equal(t, "/v1/discover", r.URL.Path) {
				return
			}

			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
				return
			}

			arrivals <- struct{}{}

			select {
			case <-gate:
			case <-ctx.Done():
				return
			}

			output := completedDiscovery(input)
			a := reservationCandidate(input, paymentID, nil, "Concurrent payment theme")
			b := reservationCandidate(input, accessID, nil, "Concurrent access theme")

			output.Candidates = []models.TaxonomyDiscoveryCandidate{a, b}
			if reverse {
				output.Candidates = []models.TaxonomyDiscoveryCandidate{b, a}
			}

			assert.NoError(t, json.NewEncoder(w).Encode(output))
		}))
	}
	firstWorker := service.NewTaxonomyClassificationJobs(first.jobs, makeClient(false))
	secondWorker := service.NewTaxonomyClassificationJobs(second.jobs, makeClient(true))

	type result struct {
		finished bool
		err      error
	}

	done := make(chan result, 2)

	go func() {
		finished, err := firstWorker.ProcessBatch(ctx, first.tenant, first.job.ID)
		done <- result{finished, err}
	}()
	go func() {
		finished, err := secondWorker.ProcessBatch(ctx, second.tenant, second.job.ID)
		done <- result{finished, err}
	}()

	for range 2 {
		select {
		case <-arrivals:
		case <-ctx.Done():
			t.Fatal("both discovery HTTP requests did not reach the barrier")
		}
	}

	close(gate)

	for range 2 {
		outcome := <-done
		require.NoError(t, outcome.err)
		require.False(t, outcome.finished)
	}

	winners := 0

	for _, fixture := range []classificationJobFixture{first, second} {
		status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		if status.Phase == "classification" {
			winners++

			require.EqualValues(t, 2, status.DiscoveryCandidateCount)
			require.EqualValues(t, 3, status.DiscoveryCompletedCount)
		} else {
			require.Equal(t, "discovery", status.Phase)
			require.Zero(t, status.DiscoveryCandidateCount)
			require.Zero(t, status.DiscoveryCompletedCount)
		}
	}

	require.Equal(t, 1, winners)

	var reservations, owners, supports int

	err := first.harness.db.QueryRow(ctx, `SELECT count(*),count(DISTINCT job_id),
 (SELECT count(*) FROM taxonomy_discovery_support WHERE candidate_id=ANY($1))
 FROM taxonomy_discovery_candidates WHERE id=ANY($1)`,
		[]uuid.UUID{paymentID, accessID}).Scan(&reservations, &owners, &supports)
	require.NoError(t, err)
	require.Equal(t, 2, reservations)
	require.Equal(t, 1, owners)
	require.Equal(t, 6, supports)
	t.Log("Concurrent opposite ordering yields one complete owner and one bounded invalid-output loser.")
}
