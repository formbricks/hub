package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

// ENG-8221: live-tree work survives curator edits. These tests drive the real worker, repository and
// curation API against Postgres; only the compute provider is synthetic.

type curationRefreshFixture struct {
	classificationJobFixture

	second directoryTree // A second top-level branch, "Billing", for merges and clashes.
}

// newCurationRefreshFixture seeds Product/Access and Billing/Invoices branches and admits a Refresh.
func newCurationRefreshFixture(t *testing.T, name string) curationRefreshFixture {
	t.Helper()

	return newCurationRefreshFixtureWithRecords(t, name, models.TaxonomyDiscoveryMinimumSupport)
}

// newCurationRefreshFixtureWithRecords admits a Refresh over count originals; more than 32 makes
// discovery and classification run in several batches.
func newCurationRefreshFixtureWithRecords(t *testing.T, name string, count int) curationRefreshFixture {
	t.Helper()

	ctx := t.Context()
	fixture := newLiveClassificationFixture(t, name)
	second := addTopicBranch(ctx, t, fixture.harness.db, fixture.tree.runID, fixture.tree.rootID, "Billing", "Invoices")

	for range count {
		fixture.records = append(fixture.records, insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		}))
	}

	fixture.record = fixture.records[0]

	job, err := fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	fixture.job = job

	return curationRefreshFixture{classificationJobFixture: fixture, second: second}
}

// liveCurationCompute is a synthetic provider. Each hook runs once, while the matching HTTP call is
// in flight, so the edit lands between the batch's claim and its checkpoint.
type liveCurationCompute struct {
	proposals            []models.TaxonomyDiscoveryCandidate // Support is filled with every record.
	assign               func(record uuid.UUID) []uuid.UUID
	evidence             map[uuid.UUID][]models.TaxonomyAssignmentEvidence // By topic; default {0,5}.
	duringDiscovery      func(ctx context.Context)
	proposalsFor         func(call int) []models.TaxonomyDiscoveryCandidate // Overrides proposals.
	onDiscovery          func(ctx context.Context, call int)                // Runs on every discovery call.
	duringClassification func(ctx context.Context)
}

func (compute liveCurationCompute) client(t *testing.T, tenant string) (*service.TaxonomyClient, <-chan models.TaxonomyClassifyRequest) {
	t.Helper()

	var (
		discovered, classified atomic.Bool
		discoveryCalls         atomic.Int64
	)

	requests := make(chan models.TaxonomyClassifyRequest, 8)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			if compute.duringDiscovery != nil {
				if discovered.CompareAndSwap(false, true) {
					compute.duringDiscovery(request.Context())
				}
			}

			call := int(discoveryCalls.Add(1))
			if compute.onDiscovery != nil {
				compute.onDiscovery(request.Context(), call)
			}

			staged := compute.proposals
			if compute.proposalsFor != nil {
				staged = compute.proposalsFor(call)
			}

			support := make([]models.TaxonomyDiscoverySupport, 0, len(input.Records))
			for _, record := range input.Records {
				support = append(support, models.TaxonomyDiscoverySupport{
					RecordID: record.ID, SourceHash: record.SourceHash,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				})
			}

			proposals := make([]models.TaxonomyDiscoveryCandidate, 0, len(staged))
			for _, proposal := range staged {
				proposal.Support = support
				proposals = append(proposals, proposal)
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(models.TaxonomyDiscoverResponse{
				TenantID: tenant, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
				Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
				Status:  models.TaxonomyClassifyCompleted, RecordsExamined: len(input.Records), Candidates: proposals,
				Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
			}))

			return
		}

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		requests <- input

		if compute.duringClassification != nil {
			if classified.CompareAndSwap(false, true) {
				compute.duringClassification(request.Context())
			}
		}

		output := models.TaxonomyClassifyResponse{
			TenantID: tenant, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Records: []models.TaxonomyClassifyRecordResult{},
		}

		offered := make(map[uuid.UUID]bool, len(input.Topics))
		for _, topic := range input.Topics {
			offered[topic.ID] = true
		}

		chunks := 1

		for _, record := range input.Records {
			assignments := []models.TaxonomyClassifyAssignment{}

			if compute.assign != nil {
				for _, topic := range compute.assign(record.ID) {
					if !offered[topic] {
						continue // A provider can only match the vocabulary it was sent.
					}

					evidence, ok := compute.evidence[topic]
					if !ok {
						evidence = []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}}
					}

					assignments = append(assignments, models.TaxonomyClassifyAssignment{TopicID: topic, Evidence: evidence})
				}
			}

			output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyCompleted,
				Assignments: assignments, Provider: "synthetic-provider", Model: "synthetic-model",
				Usage: map[string]int64{}, ChunksCompleted: &chunks, ChunksTotal: &chunks,
			})
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))

	return client, requests
}

// runToCompletion drives the worker until the job leaves queued/running.
func (fixture curationRefreshFixture) runToCompletion(t *testing.T, client *service.TaxonomyClient) *models.TaxonomyJob {
	t.Helper()

	worker := newTaxonomyTestJobs(fixture.jobs, client)
	for range 8 {
		finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		if finished {
			break
		}
	}

	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)

	return job
}

// curate calls the public curation API, as the web app does, with the next expected revision.
func (fixture curationRefreshFixture) curate(ctx context.Context, t *testing.T, method, path string, revision int64,
	body map[string]any, status int,
) {
	t.Helper()

	payload := map[string]any{
		"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": revision, "mutation_id": uuid.New(),
	}
	maps.Copy(payload, body)

	requestTaxonomyJSON(ctx, t, method, fixture.harness.server.URL+path, fixture.harness.apiKey, payload, status, nil)
}

// rename is the first curated edit of a fixture, at revision 1.
func (fixture curationRefreshFixture) rename(ctx context.Context, t *testing.T, topic uuid.UUID, label string) {
	t.Helper()
	fixture.curate(ctx, t, http.MethodPatch, "/v1/taxonomy/topics/"+topic.String(), 1,
		map[string]any{"label": label}, http.StatusOK)
}

func (fixture curationRefreshFixture) liveTopics(t *testing.T) map[uuid.UUID]string {
	t.Helper()

	tree, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)

	labels := make(map[uuid.UUID]string)

	var walk func(nodes []models.TaxonomyNode)

	walk = func(nodes []models.TaxonomyNode) {
		for _, node := range nodes {
			labels[node.ID] = node.Label
			walk(node.Children)
		}
	}
	walk(tree.Root.Children)

	return labels
}

func (fixture curationRefreshFixture) processingState(t *testing.T, record uuid.UUID) string {
	t.Helper()

	var state string
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT state FROM taxonomy_record_processing
 WHERE tenant_id=$1 AND run_id=$2 AND feedback_record_id=$3`, fixture.tenant, fixture.tree.runID, record).Scan(&state))

	return state
}

func (fixture curationRefreshFixture) assignedTopics(t *testing.T, record uuid.UUID) []uuid.UUID {
	t.Helper()

	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
	require.NoError(t, err)

	topics := make([]uuid.UUID, 0, len(assignments.Assignments))
	for _, assignment := range assignments.Assignments {
		topics = append(topics, assignment.TopicID)
	}

	return topics
}

func (fixture curationRefreshFixture) assignmentEvidence(t *testing.T, record, topic uuid.UUID,
) []models.TaxonomyAssignmentEvidence {
	t.Helper()

	var raw []byte
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT evidence FROM taxonomy_topic_assignments
 WHERE tenant_id=$1 AND run_id=$2 AND feedback_record_id=$3 AND topic_id=$4`,
		fixture.tenant, fixture.tree.runID, record, topic).Scan(&raw))

	var evidence []models.TaxonomyAssignmentEvidence
	require.NoError(t, json.Unmarshal(raw, &evidence))

	return evidence
}

func TestRefreshSurvivesRenameDuringDiscovery(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-rename-discovery")
	proposed := uuid.New()
	compute := liveCurationCompute{
		proposals: []models.TaxonomyDiscoveryCandidate{{ID: proposed, Label: "Onboarding emails"}},
		assign:    func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.topicID} },
		duringDiscovery: func(ctx context.Context) {
			fixture.rename(ctx, t, fixture.tree.topicID, "Product experience")
		},
	}
	client, requests := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State, "a rename is compatible: the Refresh must not go stale")
	require.Nil(t, job.Reason)

	classification := <-requests
	require.Contains(t, topicLabels(classification.Topics), "Product experience",
		"classification after the edit reads the renamed label")

	topics := fixture.liveTopics(t)
	require.Equal(t, "Product experience", topics[fixture.tree.topicID], "the curator's rename survives publication")
	require.Equal(t, "Onboarding emails", topics[proposed], "the Refresh still publishes its own discoveries")

	for _, record := range fixture.records {
		require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, record))
		require.Equal(t, "completed", fixture.processingState(t, record))
	}
}

func TestRefreshStampsTheRevisionProposalsPublishAtAfterACuratedEdit(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-proposal-revision")
	proposed := uuid.New()
	compute := liveCurationCompute{
		proposals: []models.TaxonomyDiscoveryCandidate{{ID: proposed, Label: "Onboarding emails"}},
		assign:    func(uuid.UUID) []uuid.UUID { return []uuid.UUID{proposed} },
		// The batch was offered revision 1 plus the proposal (sent as revision 2); the curator's
		// rename then takes revision 2 and publication of the proposal takes revision 3.
		duringClassification: func(ctx context.Context) {
			fixture.rename(ctx, t, fixture.tree.topicID, "Product experience")
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State)

	var matched, final int64
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT assignment.matched_tree_revision,run.curation_revision
 FROM taxonomy_topic_assignments assignment JOIN taxonomy_runs run ON run.id=assignment.run_id
 WHERE assignment.tenant_id=$1 AND assignment.run_id=$2 AND assignment.feedback_record_id=$3 AND assignment.topic_id=$4`,
		fixture.tenant, fixture.tree.runID, fixture.records[0], proposed).Scan(&matched, &final))
	require.Equal(t, int64(3), final)
	require.Equal(t, final, matched,
		"a match on a proposal names the revision it was published at, never one the curator's edit took")
}

func TestRefreshRenameOntoProposedNameKeepsTheCuratorsTopic(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-rename-onto-proposal")
	proposed, child := uuid.New(), uuid.New()
	compute := liveCurationCompute{
		proposals: []models.TaxonomyDiscoveryCandidate{
			{ID: proposed, Label: "Delivery delays"},
			{ID: child, ParentID: &proposed, Label: "Courier no-shows"},
		},
		assign: func(record uuid.UUID) []uuid.UUID {
			if record == fixture.records[0] {
				return []uuid.UUID{child} // Only matched to the proposal that will be dropped.
			}

			return []uuid.UUID{proposed, fixture.tree.topicID}
		},
		// The classification batch was built with the proposals; the rename lands while it computes.
		duringClassification: func(ctx context.Context) {
			fixture.rename(ctx, t, fixture.tree.topicID, "  DELIVERY   delays ")
		},
	}
	client, requests := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State)

	classification := <-requests
	require.Contains(t, topicLabels(classification.Topics), "Delivery delays", "the batch was dispatched before the rename")

	topics := fixture.liveTopics(t)
	require.Equal(t, "DELIVERY   delays", topics[fixture.tree.topicID], "the curator's topic wins")
	require.NotContains(t, topics, proposed, "the clashing proposal is dropped")
	require.NotContains(t, topics, child, "a dropped proposal takes its children with it")

	meanings := 0

	for _, label := range topics {
		if models.TaxonomyMeaningKey(label) == models.TaxonomyMeaningKey("delivery delays") {
			meanings++
		}
	}

	require.Equal(t, 1, meanings, "no duplicate topic is published")

	require.Empty(t, fixture.assignedTopics(t, fixture.records[0]))
	require.Equal(t, "pending", fixture.processingState(t, fixture.records[0]),
		"a match on a dropped proposal needs another classification")

	for _, record := range fixture.records[1:] {
		require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, record))
		require.Equal(t, "pending", fixture.processingState(t, record),
			"a record that lost one of its matches is not a complete result")
	}
}

func TestRefreshDropsProposalsMadeUnplaceableByCuration(t *testing.T) {
	cases := map[string]struct {
		label    string
		underTop bool // The proposal sits under Product instead of the root.
		edit     func(ctx context.Context, t *testing.T, fixture curationRefreshFixture)
	}{
		"added topic with the same meaning": {
			label: "Refund requests",
			edit: func(ctx context.Context, t *testing.T, fixture curationRefreshFixture) {
				fixture.curate(ctx, t, http.MethodPost, "/v1/taxonomy/topics", 1,
					map[string]any{"parent_id": fixture.second.topicID, "label": "refund requests"}, http.StatusCreated)
			},
		},
		"excluded meaning": {
			label: "Late fees",
			edit: func(ctx context.Context, t *testing.T, fixture curationRefreshFixture) {
				// After the removal no live label is "Late fees"; only the exclusion blocks the proposal.
				fixture.rename(ctx, t, fixture.second.subtopicID, "late fees")
				fixture.curate(ctx, t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.second.subtopicID.String(), 2,
					nil, http.StatusOK)
			},
		},
		"parent removed": {
			label: "Password resets", underTop: true,
			edit: func(ctx context.Context, t *testing.T, fixture curationRefreshFixture) {
				fixture.curate(ctx, t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.tree.topicID.String(), 1,
					nil, http.StatusOK)
			},
		},
		"parent merged away": {
			label: "Password resets", underTop: true,
			edit: func(ctx context.Context, t *testing.T, fixture curationRefreshFixture) {
				fixture.curate(ctx, t, http.MethodPost, "/v1/taxonomy/topics/"+fixture.tree.topicID.String()+"/merge", 1,
					map[string]any{"target_id": fixture.second.topicID}, http.StatusOK)
			},
		},
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := newCurationRefreshFixture(t, "refresh-unplaceable")
			proposed, kept := uuid.New(), uuid.New()

			proposal := models.TaxonomyDiscoveryCandidate{ID: proposed, Label: test.label}
			if test.underTop {
				proposal.ParentID = &fixture.tree.topicID
			}

			compute := liveCurationCompute{
				proposals: []models.TaxonomyDiscoveryCandidate{proposal, {ID: kept, Label: "Unrelated new theme"}},
				assign:    func(uuid.UUID) []uuid.UUID { return []uuid.UUID{kept} },
				duringClassification: func(ctx context.Context) {
					test.edit(ctx, t, fixture)
				},
			}
			client, _ := compute.client(t, fixture.tenant)

			job := fixture.runToCompletion(t, client)
			require.Equal(t, "completed", job.State, "an unplaceable proposal is dropped, not a reason to go stale")

			topics := fixture.liveTopics(t)
			require.NotContains(t, topics, proposed)
			require.Equal(t, "Unrelated new theme", topics[kept], "placeable proposals still publish")

			for _, record := range fixture.records {
				require.Equal(t, []uuid.UUID{kept}, fixture.assignedTopics(t, record))
				require.Equal(t, "completed", fixture.processingState(t, record))
			}
		})
	}
}

func TestRefreshPublishesMatchesOnAMergeTargetAndKeepsRemovedMatchesPending(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-merge-remove")
	merged := fixture.second.leafID
	direct := []models.TaxonomyAssignmentEvidence{{Start: 1, End: 4}}
	compute := liveCurationCompute{
		evidence: map[uuid.UUID][]models.TaxonomyAssignmentEvidence{fixture.tree.leafID: direct},
		assign: func(record uuid.UUID) []uuid.UUID {
			switch record {
			case fixture.records[0]:
				return []uuid.UUID{merged}
			case fixture.records[1]:
				return []uuid.UUID{merged, fixture.tree.leafID} // Both resolve to the merge target.
			default:
				return []uuid.UUID{fixture.tree.topicID, fixture.second.topicID}
			}
		},
		duringClassification: func(ctx context.Context) {
			fixture.curate(ctx, t, http.MethodPost, "/v1/taxonomy/topics/"+merged.String()+"/merge", 1,
				map[string]any{"target_id": fixture.tree.leafID}, http.StatusOK)
			fixture.curate(ctx, t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.second.topicID.String(), 2,
				nil, http.StatusOK)
			// An overlapping incoming job classifies this version first and acknowledges its receipt.
			_, err := fixture.harness.db.Exec(ctx, `DELETE FROM taxonomy_classification_changes
 WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, fixture.records[2])
			assert.NoError(t, err) // The hook runs on the provider's goroutine: no FailNow.
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State)

	require.Equal(t, []uuid.UUID{fixture.tree.leafID}, fixture.assignedTopics(t, fixture.records[0]),
		"a match on a merged topic publishes on its target")
	require.Equal(t, "completed", fixture.processingState(t, fixture.records[0]))
	require.Equal(t, []uuid.UUID{fixture.tree.leafID}, fixture.assignedTopics(t, fixture.records[1]),
		"two matches resolving to one target publish once")
	require.Equal(t, direct, fixture.assignmentEvidence(t, fixture.records[1], fixture.tree.leafID),
		"the direct match keeps its own evidence over the redirected one")

	var matched int64
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT matched_tree_revision FROM taxonomy_topic_assignments
 WHERE tenant_id=$1 AND run_id=$2 AND feedback_record_id=$3 AND topic_id=$4`,
		fixture.tenant, fixture.tree.runID, fixture.records[0], fixture.tree.leafID).Scan(&matched))
	require.Equal(t, int64(1), matched,
		"a match reports the revision its batch was computed against, not the one the job finished on")
	require.Equal(t, "completed", fixture.processingState(t, fixture.records[1]))
	require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, fixture.records[2]))
	require.Equal(t, "pending", fixture.processingState(t, fixture.records[2]),
		"a removed match needs another classification; it cannot become a successful result")

	var claimed *uuid.UUID
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT claimed_job_id
 FROM taxonomy_classification_changes WHERE tenant_id=$1 AND feedback_record_id=$2`,
		fixture.tenant, fixture.records[2]).Scan(&claimed),
		"a record left pending gets its receipt back even after another job acknowledged it")
	require.Nil(t, claimed)

	setTaxonomyAutomation(t, fixture.classificationJobFixture, true)
	retry, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, retry, "incoming automation claims the restored receipt")

	var frozen bool
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3)`, fixture.tenant, retry.ID, fixture.records[2]).Scan(&frozen))
	require.True(t, frozen)
}

func TestRefreshRequestAfterACuratedEditReplacesTheRebasedRefresh(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-replace-after-edit")
	compute := liveCurationCompute{
		duringDiscovery: func(ctx context.Context) {
			fixture.rename(ctx, t, fixture.tree.topicID, "Product experience")
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	rebased, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "running", rebased.State)
	require.EqualValues(t, 2, rebased.TreeRevision, "the checkpoint rebased the job onto the rename")

	replacement, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 2, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)
	require.NotEqual(t, fixture.job.ID, replacement.ID,
		"records classified before the edit never saw it, so a new request starts over")

	old, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", old.State)

	same, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 2, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)
	require.Equal(t, replacement.ID, same.ID, "without an edit since admission, a new request joins the running Refresh")
}

func TestRefreshRebaseKeepsTheOldReplicaFence(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-rebase-fence")
	compute := liveCurationCompute{
		duringDiscovery: func(ctx context.Context) {
			fixture.rename(ctx, t, fixture.tree.topicID, "Product experience")
		},
		duringClassification: func(ctx context.Context) {
			// An older replica writes the vocabulary without advancing curation_revision.
			_, err := fixture.harness.db.Exec(ctx, `UPDATE taxonomy_nodes SET label='Old replica rename'
 WHERE run_id=$1 AND id=$2`, fixture.tree.runID, fixture.tree.leafID)
			assert.NoError(t, err)
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "stale", job.State, "an unbumped vocabulary write after a rebase still invalidates the job")
	require.Equal(t, "snapshot_changed", *job.Reason)
}

func TestRefreshDropsAProposalAMovePushesPastTheLevelLimit(t *testing.T) {
	fixture := newCurationRefreshFixture(t, "refresh-move-past-limit")
	ctx := t.Context()

	// A leaf topic at level 1 that the curator later moves to level 4, under Access detail.
	var added models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/topics", fixture.harness.apiKey,
		map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1, "mutation_id": uuid.New(),
			"parent_id": fixture.tree.rootID, "label": "Shallow",
		}, http.StatusCreated, &added)

	shallow := added.Node.ID
	proposed, kept := uuid.New(), uuid.New()
	compute := liveCurationCompute{
		proposals: []models.TaxonomyDiscoveryCandidate{
			{ID: proposed, ParentID: &shallow, Label: "Deep proposal"},
			{ID: kept, Label: "Unrelated new theme"},
		},
		assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{kept} },
		duringClassification: func(ctx context.Context) {
			fixture.curate(ctx, t, http.MethodPost, "/v1/taxonomy/topics/"+shallow.String()+"/move", 2,
				map[string]any{"parent_id": fixture.tree.detailID}, http.StatusOK)
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State)

	topics := fixture.liveTopics(t)
	require.Equal(t, "Shallow", topics[shallow], "the curator's move stands")
	require.NotContains(t, topics, proposed, "a proposal beyond four levels is dropped")
	require.Equal(t, "Unrelated new theme", topics[kept])
}

func TestAutomaticJobsSurviveCuratedEdits(t *testing.T) {
	prepare := map[string]func(t *testing.T, fixture classificationJobFixture) (*models.TaxonomyJob, error){
		"weekly": func(t *testing.T, fixture classificationJobFixture) (*models.TaxonomyJob, error) {
			t.Helper()

			_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_active_runs
 SET activated_at=clock_timestamp()-interval '8 days' WHERE tenant_id=$1`, fixture.tenant)
			require.NoError(t, err)

			return fixture.jobs.PrepareWeeklyJob(t.Context(), fixture.tenant)
		},
		"incoming": func(t *testing.T, fixture classificationJobFixture) (*models.TaxonomyJob, error) {
			t.Helper()

			return fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
		},
	}

	for kind, admit := range prepare {
		t.Run(kind, func(t *testing.T) {
			live := newLiveClassificationFixture(t, "automatic-curation-"+kind)
			setTaxonomyAutomation(t, live, true)
			record := insertIncomingRecord(t, live)

			job, err := admit(t, live)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.Equal(t, kind, job.Kind)

			live.job = job
			fixture := curationRefreshFixture{classificationJobFixture: live}
			compute := liveCurationCompute{
				assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.leafID} },
				duringClassification: func(ctx context.Context) {
					fixture.rename(ctx, t, fixture.tree.topicID, "Product experience")
					fixture.curate(ctx, t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.tree.leafID.String(), 2,
						nil, http.StatusOK)
				},
			}
			client, _ := compute.client(t, fixture.tenant)

			finished := fixture.runToCompletion(t, client)
			require.Equal(t, "completed", finished.State, "%s work survives a rename and a removal", kind)
			require.Equal(t, "Product experience", fixture.liveTopics(t)[fixture.tree.topicID])
			require.Empty(t, fixture.assignedTopics(t, record))
			require.Equal(t, "pending", fixture.processingState(t, record),
				"a match on a topic removed mid-run needs another classification")

			var claimed *uuid.UUID
			require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT claimed_job_id
 FROM taxonomy_classification_changes WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, record).Scan(&claimed),
				"the pending record keeps its source receipt")
			require.Nil(t, claimed, "the kept receipt is handed back to incoming automation")

			// Even when the job that left it pending then ended unfinished (a partial publication
			// followed by a failed peer), its completed input does not block the retry.
			_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_jobs SET state='failed'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, finished.ID)
			require.NoError(t, err)

			retry, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, retry, "incoming automation retries the record against the curated tree")
			require.Equal(t, int64(1), retry.RecordCount)
		})
	}
}

func TestRefreshDropsProposalsThatNoLongerFitTheTree(t *testing.T) {
	topicLimit := curatedTopicLimitGrowth
	cases := map[string]struct {
		grow    string
		records int
	}{
		// The curated tree grows to the topic limit after the last batch was claimed.
		"topic limit": {topicLimit, models.TaxonomyDiscoveryMinimumSupport},
		// It grows before a later batch is claimed: that batch is offered only the live tree.
		"topic limit before a later batch": {topicLimit, 40},
		// The curated vocabulary grows to the encoded byte limit through matching names.
		"vocabulary bytes": {`WITH bump AS (UPDATE taxonomy_runs
 SET curation_revision=curation_revision+1 WHERE id=$1 RETURNING id)
 UPDATE taxonomy_nodes node SET matching_synonyms=ARRAY(SELECT repeat('x',2000)||n
 FROM generate_series(1,$3::int) n) FROM bump WHERE node.run_id=bump.id AND node.parent_id=$2
 AND node.label='Billing'`, models.TaxonomyDiscoveryMinimumSupport},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := newCurationRefreshFixtureWithRecords(t, "refresh-capacity", testCase.records)
			proposed := uuid.New()
			// records[0] is in the first classification batch: record IDs are time-ordered UUIDv7s
			// and batches follow record ID order.
			compute := liveCurationCompute{
				// Only the first discovery batch proposes; a later one would restage the same identity.
				proposalsFor: func(call int) []models.TaxonomyDiscoveryCandidate {
					if call != 1 {
						return nil
					}

					return []models.TaxonomyDiscoveryCandidate{{ID: proposed, Label: "One topic too many"}}
				},
				assign: func(record uuid.UUID) []uuid.UUID {
					if record == fixture.records[0] {
						return []uuid.UUID{proposed}
					}

					return []uuid.UUID{fixture.tree.topicID}
				},
				// During the first classification batch, the curated tree grows to its limit. The hook
				// runs on the provider's goroutine: no FailNow.
				duringClassification: func(ctx context.Context) {
					assert.NoError(t, growCuratedTree(ctx, fixture, testCase.grow, models.MaxCuratedTaxonomyTopics))
				},
			}
			client, _ := compute.client(t, fixture.tenant)

			job := fixture.runToCompletion(t, client)
			require.Equal(t, "completed", job.State, "results that fit still publish: %s", reasonOf(job))
			require.NotContains(t, fixture.liveTopics(t), proposed, "the live tree stays processable")
			require.Empty(t, fixture.assignedTopics(t, fixture.records[0]))
			require.Equal(t, "pending", fixture.processingState(t, fixture.records[0]))

			for _, record := range fixture.records[1:] {
				require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, record))
				require.Equal(t, "completed", fixture.processingState(t, record))
			}
		})
	}
}

func TestRefreshRenameOntoAProposalMidDiscoveryDropsIt(t *testing.T) {
	fixture := newCurationRefreshFixtureWithRecords(t, "refresh-rename-mid-discovery", 40)
	proposed, child := uuid.New(), uuid.New()

	var discoveries atomic.Int64

	// The first discovery batch stages the proposals; the rename lands during the second.
	compute := liveCurationCompute{assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.topicID} }}
	compute.proposalsFor = func(call int) []models.TaxonomyDiscoveryCandidate {
		if call != 1 {
			return nil
		}

		return []models.TaxonomyDiscoveryCandidate{
			{ID: proposed, Label: "Delivery delays"},
			{ID: child, ParentID: &proposed, Label: "Courier no-shows"},
		}
	}
	compute.onDiscovery = func(ctx context.Context, call int) {
		discoveries.Add(1)

		if call == 2 {
			fixture.rename(ctx, t, fixture.tree.topicID, "delivery delays")
		}
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State)
	require.GreaterOrEqual(t, discoveries.Load(), int64(2), "discovery ran in more than one batch")

	topics := fixture.liveTopics(t)
	require.Equal(t, "delivery delays", topics[fixture.tree.topicID], "the curator's topic wins")
	require.NotContains(t, topics, proposed)
	require.NotContains(t, topics, child)

	for _, record := range fixture.records {
		require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, record))
	}
}

// growCuratedTree runs a growth statement, then refreshes the planner statistics a live tree would
// have: thousands of nodes added in one statement leave them stale, and publication's view joins
// then nested-loop over the whole tree for minutes.
func growCuratedTree(ctx context.Context, fixture curationRefreshFixture, grow string, limit int) error {
	if _, err := fixture.harness.db.Exec(ctx, grow, fixture.tree.runID, fixture.tree.rootID, limit); err != nil {
		return fmt.Errorf("grow curated tree: %w", err)
	}

	if _, err := fixture.harness.db.Exec(ctx, `ANALYZE taxonomy_nodes`); err != nil {
		return fmt.Errorf("analyze grown tree: %w", err)
	}

	return nil
}

// curatedTopicLimitGrowth grows the curated tree to the topic limit as one bumped curated edit.
// $1 run, $2 root, $3 the limit.
const curatedTopicLimitGrowth = `WITH bump AS (UPDATE taxonomy_runs
 SET curation_revision=curation_revision+1 WHERE id=$1 RETURNING id)
 INSERT INTO taxonomy_nodes (id,run_id,parent_id,node_type,label,original_label,level,sort_order)
 SELECT gen_random_uuid(),bump.id,$2,'leaf','Bulk '||n,'Bulk '||n,1,100+n
 FROM bump CROSS JOIN generate_series(1,$3::int-(SELECT count(*) FROM taxonomy_nodes
 WHERE run_id=$1 AND node_type<>'root' AND removed_at IS NULL)::int) n`

func TestRefreshStagesNoProposalsWhileACuratedAddFillsTheTree(t *testing.T) {
	fixture := newCurationRefreshFixtureWithRecords(t, "refresh-capacity-discovery", 40)
	first, second, third := uuid.New(), uuid.New(), uuid.New()

	// The first discovery batch stages two proposals. During the second, a curated add leaves the
	// tree room for one topic, and that batch proposes a third: the two already staged count.
	compute := liveCurationCompute{assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.topicID} }}
	compute.proposalsFor = func(call int) []models.TaxonomyDiscoveryCandidate {
		switch call {
		case 1:
			return []models.TaxonomyDiscoveryCandidate{{ID: first, Label: "First theme"}, {ID: second, Label: "Second theme"}}
		case 2:
			return []models.TaxonomyDiscoveryCandidate{{ID: third, Label: "No room for this"}}
		default:
			return nil
		}
	}
	compute.onDiscovery = func(ctx context.Context, call int) {
		if call == 2 {
			// The hook runs on the provider's goroutine: no FailNow.
			assert.NoError(t, growCuratedTree(ctx, fixture, curatedTopicLimitGrowth, models.MaxCuratedTaxonomyTopics-1))
		}
	}
	client, _ := compute.client(t, fixture.tenant)

	job := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", job.State, reasonOf(job))
	require.EqualValues(t, 2, job.DiscoveryCandidateCount, "nothing is staged past the room the curated tree leaves")

	topics := fixture.liveTopics(t)
	for _, proposal := range []uuid.UUID{first, second, third} {
		require.NotContains(t, topics, proposal, "the proposals do not fit the curated tree")
	}

	for _, record := range fixture.records {
		require.Equal(t, []uuid.UUID{fixture.tree.topicID}, fixture.assignedTopics(t, record))
	}
}

// Private trees (initial, draft) are never curated mid-run, so a revision bump there means
// something else rewrote the tree: those jobs keep the strict snapshot and go stale.
func TestInitialGenerationStaysStrictOnARevisionBump(t *testing.T) {
	harness := setupTaxonomyAPIServer(t, withTaxonomyEmbeddingModel(""))
	scope := uniqueDirectoryTaxonomyScope("initial-strict")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	for range models.TaxonomyDiscoveryMinimumSupport {
		insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: models.TaxonomyDiscoveryMinimumSupport,
	})
	require.NoError(t, err)
	require.True(t, created)

	compute := liveCurationCompute{
		proposals: []models.TaxonomyDiscoveryCandidate{{ID: uuid.New(), Label: "Onboarding emails"}},
		duringDiscovery: func(ctx context.Context) {
			_, err := harness.db.Exec(ctx, `UPDATE taxonomy_runs SET curation_revision=curation_revision+1
 WHERE tenant_id=$1 AND id=$2`, scope.TenantID, job.RunID)
			assert.NoError(t, err) // The hook runs on the provider's goroutine: no FailNow.
		},
	}
	client, _ := compute.client(t, scope.TenantID)
	worker := newTaxonomyTestJobs(jobs, client)

	for range 8 {
		finished, err := worker.ProcessBatch(t.Context(), scope.TenantID, job.ID)
		require.NoError(t, err)

		if finished {
			break
		}
	}

	finished, err := jobs.GetJob(t.Context(), scope.TenantID, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", finished.State, "a private-tree job does not rebase")
	require.NotNil(t, finished.Reason)
	require.Equal(t, "snapshot_changed", *finished.Reason)
}

// failIncomingJob runs an incoming job against a provider that rejects it permanently, which ends the
// job unsupported without a retry.
func failIncomingJob(t *testing.T, fixture classificationJobFixture, jobID uuid.UUID) {
	t.Helper()

	reason := "provider_authentication"
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		output := models.TaxonomyClassifyResponse{
			TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Records: []models.TaxonomyClassifyRecordResult{},
		}
		for _, record := range input.Records {
			output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyUnsupported,
				Reason: &reason, Assignments: []models.TaxonomyClassifyAssignment{},
				Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
			})
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))

	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, jobID)
	require.NoError(t, err)
	require.True(t, finished)

	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, jobID)
	require.NoError(t, err)
	require.Equal(t, "unsupported", job.State)
}

// admitRemovingRefresh admits a Refresh that matches every record to the leaf topic, which the curator
// removes while the Refresh classifies, so each record it classifies is left pending.
func admitRemovingRefresh(t *testing.T, live classificationJobFixture) (curationRefreshFixture, *service.TaxonomyClient) {
	t.Helper()

	job, err := live.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: live.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: live.tree.rootID,
	})
	require.NoError(t, err)

	live.job = job
	fixture := curationRefreshFixture{classificationJobFixture: live}
	compute := liveCurationCompute{
		assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.leafID} },
		duringClassification: func(ctx context.Context) {
			fixture.curate(ctx, t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.tree.leafID.String(), 1,
				nil, http.StatusOK)
		},
	}
	client, _ := compute.client(t, fixture.tenant)

	return fixture, client
}

func TestIncomingRetriesAHandedBackRecordItFailedEarlier(t *testing.T) {
	live := newLiveClassificationFixture(t, "incoming-retry-after-failure")
	setTaxonomyAutomation(t, live, true)
	record := insertIncomingRecord(t, live)

	failed, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.NotNil(t, failed)
	failIncomingJob(t, live, failed.ID)

	again, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.Nil(t, again, "a version an unfinished incoming job failed is not retried on its own")

	fixture, client := admitRemovingRefresh(t, live)
	refresh := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", refresh.State)
	require.Equal(t, "pending", fixture.processingState(t, record))

	retry, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.NotNil(t, retry, "a Refresh that handed the record back lifts the earlier failure")
	require.Equal(t, int64(1), retry.RecordCount)

	failIncomingJob(t, live, retry.ID)

	loop, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.Nil(t, loop, "a retry that fails again is not retried forever")
}

func TestIncomingDoesNotLoopOnAHandedBackRecordWhoseRetryEndsWithoutAResult(t *testing.T) {
	live := newLiveClassificationFixture(t, "incoming-retry-no-result")
	setTaxonomyAutomation(t, live, true)
	record := insertIncomingRecord(t, live)

	fixture, client := admitRemovingRefresh(t, live)
	require.Equal(t, "completed", fixture.runToCompletion(t, client).State)
	require.Equal(t, "pending", fixture.processingState(t, record))

	retry, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.NotNil(t, retry)

	// The retry ends through a path that records no per-record result, so the hand-back's pending
	// row is still the newest one. Only the job's end time tells the two apart.
	_, err = live.harness.db.Exec(t.Context(), `WITH ended AS (
 UPDATE taxonomy_classification_jobs SET state='unsupported',reason='provider_authentication',updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2 RETURNING id
 ), inputs AS (
 UPDATE taxonomy_classification_inputs SET state='unsupported' WHERE tenant_id=$1 AND job_id IN (SELECT id FROM ended)
 ) UPDATE taxonomy_classification_changes SET claimed_job_id=NULL WHERE tenant_id=$1 AND claimed_job_id=$2`,
		live.tenant, retry.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", fixture.processingState(t, record))

	loop, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.Nil(t, loop, "a hand-back older than the failed retry does not lift its exclusion again")
}

func TestRefreshLeavesAReceiptAnotherOpenJobClaims(t *testing.T) {
	live := newLiveClassificationFixture(t, "refresh-foreign-claim")
	setTaxonomyAutomation(t, live, true)
	record := insertIncomingRecord(t, live)

	incoming, err := live.jobs.PrepareIncomingJob(t.Context(), live.tenant)
	require.NoError(t, err)
	require.NotNil(t, incoming, "an open incoming job claims the record's receipt")

	fixture, client := admitRemovingRefresh(t, live)
	refresh := fixture.runToCompletion(t, client)
	require.Equal(t, "completed", refresh.State)
	require.Equal(t, "pending", fixture.processingState(t, record))

	var claimed *uuid.UUID
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT claimed_job_id
 FROM taxonomy_classification_changes WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, record).Scan(&claimed),
		"a pending record does not acknowledge a receipt another open job holds")
	require.NotNil(t, claimed)
	require.Equal(t, incoming.ID, *claimed, "the open incoming job keeps its claim")
}

func TestAnOlderJobDoesNotReopenARecordANewerJobCompleted(t *testing.T) {
	// More than one classification batch, so the curator can act between them.
	fixture := newCurationRefreshFixtureWithRecords(t, "refresh-keeps-newer-completion", 40)
	compute := liveCurationCompute{assign: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{fixture.tree.leafID} }}
	client, _ := compute.client(t, fixture.tenant)
	worker := newTaxonomyTestJobs(fixture.jobs, client)

	var newer, untouched uuid.UUID

	for range 12 {
		finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		if finished {
			break
		}

		if newer != uuid.Nil {
			continue
		}

		var classified []uuid.UUID

		rows, err := fixture.harness.db.Query(t.Context(), `SELECT feedback_record_id FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND state='completed' ORDER BY feedback_record_id LIMIT 2`, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		for rows.Next() {
			var id uuid.UUID
			require.NoError(t, rows.Scan(&id))
			classified = append(classified, id)
		}

		require.NoError(t, rows.Err())

		if len(classified) < 2 {
			continue
		}

		// The Refresh matched both to the leaf; the curator removes it before the Refresh publishes.
		newer, untouched = classified[0], classified[1]

		fixture.curate(t.Context(), t, http.MethodDelete, "/v1/taxonomy/topics/"+fixture.tree.leafID.String(), 1,
			nil, http.StatusOK)

		// Another job classifies one of them against the curated tree and publishes first.
		_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state)
 SELECT $3,tenant_id,feedback_record_id,source_hash,'completed' FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$4`, fixture.tenant, fixture.job.ID, fixture.tree.runID, newer)
		require.NoError(t, err)
	}

	require.NotEqual(t, uuid.Nil, newer, "the Refresh classified records before it published")

	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", job.State)
	require.Equal(t, "completed", fixture.processingState(t, newer),
		"a newer completed result for the same answer is not reopened by an older job")
	require.Equal(t, "pending", fixture.processingState(t, untouched),
		"without a newer result, a match on a removed topic still leaves the record pending")
}
