package tests

import (
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func newInitialGenerationFixture(t *testing.T, name string) classificationJobFixture {
	t.Helper()
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope(name).TenantID
	cleanupTaxonomyTenant(t.Context(), t, harness.db, tenant)

	records := make([]uuid.UUID, 0, 3)
	for range 3 {
		records = append(records, insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: tenant, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		}))
	}

	return classificationJobFixture{
		harness: harness, tenant: tenant, records: records, record: records[0],
		jobs: repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits()),
	}
}

func TestInitialGenerationConcurrentAdmissionHasOneFrozenJob(t *testing.T) {
	fixture := newInitialGenerationFixture(t, "initial-concurrent")
	input := models.InitialTaxonomyGenerationInput{TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3}

	type outcome struct {
		job     *models.TaxonomyJob
		created bool
		err     error
	}

	outcomes := make([]outcome, 8)

	var wait sync.WaitGroup
	for index := range outcomes {
		wait.Go(func() {
			outcomes[index].job, outcomes[index].created, outcomes[index].err = fixture.jobs.CreateInitialGeneration(t.Context(), input)
		})
	}

	wait.Wait()

	created := 0

	var id uuid.UUID

	for _, result := range outcomes {
		require.NoError(t, result.err)
		require.NotNil(t, result.job)

		if id == uuid.Nil {
			id = result.job.ID
		}

		require.Equal(t, id, result.job.ID)
		require.EqualValues(t, 3, result.job.RecordCount)

		if result.created {
			created++
		}
	}

	require.Equal(t, 1, created)
}

func TestInitialGenerationHonorsPurgeAndCannotReplaceALiveTree(t *testing.T) {
	fixture := newInitialGenerationFixture(t, "initial-purge")
	release := holdTenantWriteLock(t.Context(), t, fixture.harness.db, fixture.tenant, false)
	_, _, err := fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.ErrorIs(t, err, huberrors.ErrTenantWriteConflict)
	release()

	job, created, err := fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, job)

	live := newLiveClassificationFixture(t, "initial-no-replacement")
	_, _, err = live.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: live.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.ErrorIs(t, err, huberrors.ErrConflict)
	tree, err := live.harness.repo.GetTopics(t.Context(), live.tenant)
	require.NoError(t, err)
	require.Equal(t, live.tree.rootID, tree.TreeID)
}

func TestInitialGenerationFailedContextDeliveryKeepsTheLastCompleteSnapshot(t *testing.T) {
	for _, applied := range []bool{false, true} {
		name := "none"
		if applied {
			name = "applied"
		}

		t.Run(name, func(t *testing.T) {
			fixture := newInitialGenerationFixture(t, "initial-context-"+name)
			body := map[string]any{
				"tenant_id": fixture.tenant, "configuration_revision": 1, "graph_id": "applied-graph", "graph_revision": 1,
				"document": map[string]any{"schemaVersion": 1, "sections": []any{}},
			}

			endpoint := fixture.harness.server.URL + "/v1/taxonomy/context"
			if applied {
				requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, fixture.harness.apiKey, body, http.StatusOK, nil)
			}

			body["configuration_revision"], body["graph_revision"] = 2, 2
			body["document"] = map[string]any{"schemaVersion": 2, "sections": []any{}}
			requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, fixture.harness.apiKey, body, http.StatusBadRequest, nil)
			job, created, err := fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
				TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
			})
			require.NoError(t, err)
			require.True(t, created)

			if applied {
				require.NotNil(t, job.Context.GraphID)
				require.Equal(t, "applied-graph", *job.Context.GraphID)
				require.EqualValues(t, 1, job.Context.Revision)
			} else {
				require.Nil(t, job.Context.GraphID)
				require.Zero(t, job.Context.Revision)
			}
		})
	}
}
