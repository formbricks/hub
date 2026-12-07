package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyConcurrentDiscoveryErasureClearsUnsupportedLabel(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "specdurable-concurrent-erasure", 4)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	topic := uuid.New()
	client, paths := discoveryPublicationClient(t, fixture.tenant, topic)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, "/v1/discover", <-paths)

	eraseTwoDiscoverySourcesConcurrently(ctx, t, fixture)

	var (
		label     string
		discarded bool
		supports  int
	)

	err = fixture.harness.db.QueryRow(ctx, `SELECT label,discarded,(SELECT count(*) FROM taxonomy_discovery_support support
 WHERE support.job_id=candidate.job_id AND support.candidate_id=candidate.id)
 FROM taxonomy_discovery_candidates candidate WHERE job_id=$1 AND tenant_id=$2 AND id=$3`,
		fixture.job.ID, fixture.tenant, topic).Scan(&label, &discarded, &supports)
	require.NoError(t, err)
	require.Equal(t, 2, supports)
	require.True(t, discarded, "two committed erasures leave only two supporting originals")
	require.Empty(t, label, "source erasure must clear unsupported derived labels immediately")
}

func TestTaxonomyDiscoveryRejectsExistingIdentitiesThroughHTTP(t *testing.T) {
	for _, kind := range []string{"hidden root", "retired topic", "foreign topic", "foreign staged topic"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "specdurable-identity", 3)

			id := fixture.tree.rootID

			switch kind {
			case "retired topic":
				_, err := fixture.harness.repo.RemoveTopic(t.Context(), fixture.tree.leafID, models.RemoveTaxonomyTopicRequest{
					TenantID: fixture.tenant, ActorID: "fixture-manager", ExpectedRevision: 1, MutationID: uuid.New(),
				})
				require.NoError(t, err)
				fixture.job, err = fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
					TenantID: fixture.tenant, ActorID: "fixture-manager", ExpectedRevision: 2,
					MutationID: uuid.New(), TreeID: fixture.tree.rootID,
				})
				require.NoError(t, err)

				id = fixture.tree.leafID
			case "foreign topic":
				foreign := newLiveClassificationFixture(t, "specdurable-foreign")
				id = foreign.tree.leafID
			case "foreign staged topic":
				foreign := newClassificationJobFixtureWithRecords(t, "discovery-reserved-identity", 3)
				id = uuid.New()
				otherClient, otherPaths := discoveryPublicationClient(t, foreign.tenant, id)
				_, err := service.NewTaxonomyClassificationJobs(foreign.jobs, otherClient).
					ProcessBatch(t.Context(), foreign.tenant, foreign.job.ID)
				require.NoError(t, err)
				require.Equal(t, "/v1/discover", <-otherPaths)
			}

			client, paths := discoveryPublicationClient(t, fixture.tenant, id)
			_, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
				ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "/v1/discover", <-paths)

			var staged int

			err = fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_discovery_candidates
 WHERE job_id=$1 AND tenant_id=$2`, fixture.job.ID, fixture.tenant).Scan(&staged)
			require.NoError(t, err)
			require.Zero(t, staged, "discovery candidate UUID must be new, including hidden, retired, and foreign identities")
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "discovery", status.Phase)
			require.Zero(t, status.DiscoveryCompletedCount)

			for attempt := 2; attempt <= 5; attempt++ {
				finished, processErr := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
					ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
				require.NoError(t, processErr)
				require.Equal(t, attempt == 5, finished)
				require.Equal(t, "/v1/discover", <-paths, "invalid identities never reach historical compute")
			}

			status, err = fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "failed", status.State)
		})
	}
}

func eraseTwoDiscoverySourcesConcurrently(ctx context.Context, t *testing.T, fixture classificationJobFixture) {
	t.Helper()

	first, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = first.Rollback(context.WithoutCancel(ctx)) }()

	second, err := fixture.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = second.Rollback(context.WithoutCancel(ctx)) }()

	_, err = first.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, repository.TenantWriteLockKey(fixture.tenant))
	require.NoError(t, err)
	_, err = second.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, repository.TenantWriteLockKey(fixture.tenant))
	require.NoError(t, err)
	_, err = first.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.records[0])
	require.NoError(t, err)

	var firstPID, secondPID int
	require.NoError(t, first.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&firstPID))
	require.NoError(t, second.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&secondPID))

	done := make(chan error, 1)

	go func() {
		_, deleteErr := second.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.records[1])
		done <- deleteErr
	}()

	completed := false

	var deletionErr error

	require.Eventually(t, func() bool {
		select {
		case deletionErr = <-done:
			completed = true

			return true
		default:
		}

		var waiting bool

		err := fixture.harness.db.QueryRow(ctx, `SELECT $1=ANY(pg_blocking_pids($2))`, firstPID, secondPID).Scan(&waiting)

		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, deletionErr)
	require.NoError(t, first.Commit(ctx))

	if !completed {
		require.NoError(t, <-done)
	}

	require.NoError(t, second.Commit(ctx))
}
