package tests

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestOversizedLegacyHistoryHasAPreservingReviewedStartOverUpgradePath(t *testing.T) {
	fixture := newStartOverFixture(t, "legacy-preflight-remediation")
	clean, err := fixture.harness.repo.PreflightTaxonomyUpgrade(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.True(t, clean.Ready)
	_, err = fixture.harness.repo.PreflightTaxonomyUpgrade(t.Context(), fixture.tenant, uuid.New())
	require.ErrorIs(t, err, huberrors.ErrConflict)
	_, err = fixture.harness.repo.PreflightTaxonomyUpgrade(t.Context(), "foreign-preflight-tenant", fixture.tree.runID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	_, err = fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "analyst", MutationID: uuid.New(),
	})
	require.NoError(t, err)

	var removed uuid.UUID

	err = fixture.harness.db.QueryRow(t.Context(), `INSERT INTO taxonomy_nodes
 (run_id,parent_id,node_type,label,original_label,level,removed_at,matching_synonyms)
 VALUES($1,$2,'branch','Older rejected theme','Older rejected original',1,NOW(),
 ARRAY(SELECT 'Old rejected name '||number||repeat('h',900) FROM generate_series(1,10000) number)) RETURNING id`,
		fixture.tree.runID, fixture.tree.rootID).Scan(&removed)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_node_events
 (tenant_id,scope_type,source_type,source_id,field_id,run_id,node_id,event_type,actor_id,old_value,new_value)
 VALUES($1,'directory','','','',$2,$3,'soft_remove','previous-manager','{}'::jsonb,'{}'::jsonb)`,
		fixture.tenant, fixture.tree.runID, removed)
	require.NoError(t, err)
	blocked, err := fixture.harness.repo.PreflightTaxonomyUpgrade(t.Context(), fixture.tenant, fixture.tree.runID)
	require.NoError(t, err)
	require.False(t, blocked.Ready)
	require.Equal(t, "reviewed_start_over", blocked.Remediation)
	binary := filepath.Join(t.TempDir(), "taxonomy-preflight")
	//nolint:gosec // Fixed source package and a test-owned executable path; no shell or user input.
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../cmd/taxonomy-preflight")
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, "%s", buildOutput)
	assertUpgradePreflightCLI(t, binary, fixture.tenant, fixture.tree.runID, 2)

	var (
		adopted    bool
		exclusions int
	)

	err = fixture.harness.db.QueryRow(t.Context(), `SELECT exclusions_adopted_at IS NOT NULL,
 (SELECT count(*) FROM taxonomy_topic_exclusions WHERE run_id=$2 AND tenant_id=$1)
 FROM taxonomy_runs WHERE id=$2 AND tenant_id=$1`, fixture.tenant, fixture.tree.runID).Scan(&adopted, &exclusions)
	require.NoError(t, err)
	require.False(t, adopted, "preflight must roll back its adoption rehearsal")
	require.Zero(t, exclusions)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/topics", fixture.harness.apiKey,
		map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "analyst", "expected_revision": 1,
			"mutation_id": uuid.New(), "parent_id": fixture.tree.rootID, "label": "Billing",
		}, http.StatusBadRequest, nil)

	input := fixture.input
	input.Request.MutationID = uuid.New()
	draft, err := fixture.jobs.CreateDraft(t.Context(), input)
	require.NoError(t, err)

	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client)
	for range 2 {
		_, err = worker.ProcessBatch(t.Context(), fixture.tenant, draft.JobID)
		require.NoError(t, err)
	}

	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID, "reviewing a replacement must retain the previous live tree")
	applying, err := fixture.jobs.ApplyDraft(t.Context(), draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "analyst", MutationID: uuid.New(),
	})
	require.NoError(t, err)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
	require.NoError(t, err)
	require.True(t, finished)
	live, err = fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, draft.RunID, live.RunID)
	healthy, err := fixture.harness.repo.PreflightTaxonomyUpgrade(t.Context(), fixture.tenant, live.RunID)
	require.NoError(t, err)
	require.True(t, healthy.Ready)
	assertUpgradePreflightCLI(t, binary, fixture.tenant, live.RunID, 0)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/topics", fixture.harness.apiKey,
		map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "analyst", "expected_revision": live.Revision,
			"mutation_id": uuid.New(), "parent_id": live.TreeID, "label": "Billing",
		}, http.StatusCreated, nil)

	var retained int

	err = fixture.harness.db.QueryRow(t.Context(), `SELECT cardinality(matching_synonyms)
 FROM taxonomy_nodes WHERE run_id=$1 AND id=$2`, fixture.tree.runID, removed).Scan(&retained)
	require.NoError(t, err)
	require.Equal(t, 10000, retained, "the previous lifetime's history must never be truncated")

	for _, record := range fixture.records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Equal(t, "classified", assignments.Status)
	}
}

func assertUpgradePreflightCLI(t *testing.T, binary, tenant string, runID uuid.UUID, expectedExit int) {
	t.Helper()
	//nolint:gosec // The executable was just built in t.TempDir; fixture identities are separate argv values.
	command := exec.CommandContext(t.Context(), binary, "-tenant-id", tenant, "-run-id", runID.String())

	output, err := command.Output()
	if expectedExit == 0 {
		require.NoError(t, err)
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, expectedExit, exit.ExitCode(), "%s", exit.Stderr)
	}

	var report repository.TaxonomyUpgradePreflight
	require.NoError(t, json.Unmarshal(output, &report))
	require.Equal(t, runID, report.RunID)
	require.Equal(t, expectedExit == 0, report.Ready)
}
