// Package embeddingharness exercises the shipping API and worker against a disposable database.
package embeddingharness

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

const (
	pollInterval = 100 * time.Millisecond
	phaseTimeout = 40 * time.Second
	fixtureSize  = 256
	maxInput     = 12_000
)

type harness struct {
	db          *pgxpool.Pool
	provider    *syntheticProvider
	http        *http.Client
	apiURL      string
	apiKey      string
	binDir      string
	runDir      string
	environment []string
	report      runReport
}

type childProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error // written before done closes
}

func TestEmbeddingHarness(t *testing.T) {
	binDir := os.Getenv("HUB_EMBEDDING_HARNESS_BIN")
	if binDir == "" {
		t.Skip("run make test-embedding-harness against a disposable migrated database")
	}

	run := newHarness(t, binDir)
	run.report.writeOnCleanup(t, run.provider)

	api := run.start(t, "hub-api")
	await(t, "API health", func() bool {
		api.requireRunning(t)

		return run.healthy(t.Context())
	})

	worker := run.start(t, "hub-worker")
	await(t, "provider rejected the worker preflight", func() bool {
		worker.requireRunning(t)

		return run.provider.snapshot().AuthRejected > 0
	})
	require.False(t, run.ready(t), "an auth failure must prevent readiness")
	run.provider.authorize()
	await(t, "worker readiness after provider recovery", func() bool { return run.ready(t) })

	tenants := run.provider.tenants
	first, err := run.create(t.Context(), tenants[0], "synthetic repair fixture one")
	require.NoError(t, err)
	second, err := run.create(t.Context(), tenants[1], "synthetic repair fixture two")
	require.NoError(t, err)

	fixtures := []models.EmbeddingTarget{
		{FeedbackRecordID: first, TenantID: tenants[0]},
		{FeedbackRecordID: second, TenantID: tenants[1]},
	}
	run.awaitCurrent(t, fixtures, modelName, models.EmbeddingInputKindRaw)
	taxonomyModel := service.TaxonomyEmbeddingModel(modelName, "")
	run.awaitCurrent(t, fixtures, taxonomyModel, models.EmbeddingInputKindTaxonomyTranslated)

	repo := repository.NewEmbeddingsRepository(run.db)
	count, err := repo.CountCurrentEmbeddingTargets(t.Context(), []models.EmbeddingTarget{
		{FeedbackRecordID: first, TenantID: tenants[1]},
		{FeedbackRecordID: second, TenantID: tenants[0]},
	}, modelName, models.EmbeddingInputKindRaw)
	require.NoError(t, err)
	require.Zero(t, count, "the bulk count must match each record to its own tenant")

	require.NoError(t, run.search(t.Context(), tenants[0], first, second))
	require.NoError(t, run.search(t.Context(), tenants[1], second, first))

	records := run.traffic(t, []uuid.UUID{first, second})
	drainStart := time.Now()

	run.awaitCurrent(t, records, modelName, models.EmbeddingInputKindRaw)
	run.report.Current = len(records)
	run.awaitCurrent(t, records, taxonomyModel, models.EmbeddingInputKindTaxonomyTranslated)
	run.report.TaxonomyCurrent = len(records)
	run.report.DrainSeconds = time.Since(drainStart).Seconds()
	require.LessOrEqual(t, run.provider.snapshot().LargestInputBytes, maxInput, "provider input must stay within the cap")
	require.GreaterOrEqual(t, run.provider.snapshot().LargestInputBytes, maxInput-3, "exercise the UTF-8 cap boundary")
	run.verifyRepair(t, worker, records[len(records)-8:], fixtures[0], taxonomyModel)

	await(t, "the embedding queues drained", func() bool { return run.report.sampleQueue(t, run.db) == 0 })

	var failed int
	require.NoError(t, run.db.QueryRow(t.Context(), `
		SELECT count(*) FROM river_job WHERE kind = 'feedback_embedding' AND state IN ('cancelled', 'discarded')
	`).Scan(&failed))
	require.Zero(t, failed, "every eligible synthetic record must converge without final failures")
}

func newHarness(t *testing.T, binDir string) *harness {
	t.Helper()

	dbURL := os.Getenv("HUB_EMBEDDING_HARNESS_DATABASE_URL")
	require.NotEmpty(t, dbURL, "set HUB_EMBEDDING_HARNESS_DATABASE_URL to the disposable database URL")

	dbConfig, err := pgxpool.ParseConfig(dbURL)
	require.NoError(t, err)
	require.True(t, net.ParseIP(dbConfig.ConnConfig.Host).IsLoopback(), "use a literal loopback address")
	require.Equal(t, "embedding_harness", dbConfig.ConnConfig.Database)

	for _, fallback := range dbConfig.ConnConfig.Fallbacks {
		require.True(t, net.ParseIP(fallback.Host).IsLoopback(), "every database address must be loopback")
	}

	db, err := pgxpool.NewWithConfig(t.Context(), dbConfig)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	var empty bool
	require.NoError(t, db.QueryRow(t.Context(), `
		SELECT NOT EXISTS (SELECT 1 FROM feedback_records) AND NOT EXISTS (SELECT 1 FROM river_job)
	`).Scan(&empty))
	require.True(t, empty, "use a fresh migrated database for each harness invocation")

	provider := &syntheticProvider{
		key: uuid.NewString(), policyKey: uuid.NewString(), limited: make(map[string]bool), inputCalls: make(map[string]int),
		tenants: [2]string{"harness-a-" + uuid.NewString(), "harness-b-" + uuid.NewString()},
	}
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)

	var listen net.ListenConfig

	listener, err := listen.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	address := listener.Addr().(*net.TCPAddr)
	require.NoError(t, listener.Close())

	binDir, err = filepath.Abs(binDir)
	require.NoError(t, err)
	runDir := t.TempDir()
	apiKey := uuid.NewString()

	return &harness{
		db:       db,
		provider: provider,
		http:     &http.Client{Timeout: 5 * time.Second},
		apiURL:   "http://" + address.String(),
		apiKey:   apiKey,
		binDir:   binDir,
		runDir:   runDir,
		environment: []string{
			"DATABASE_URL=" + dbURL, "API_KEY=" + apiKey, fmt.Sprintf("PORT=%d", address.Port),
			"OTEL_METRICS_EXPORTER=none", "OTEL_TRACES_EXPORTER=none", "LOG_LEVEL=warn",
			"EMBEDDING_PROVIDER=openai", "EMBEDDING_MODEL=" + modelName, "EMBEDDING_RESPONSE_MODEL=" + modelName,
			"EMBEDDING_BASE_URL=" + server.URL + "/v1", "EMBEDDING_PROVIDER_API_KEY=" + provider.key,
			"EMBEDDING_MAX_CONCURRENT=8", "EMBEDDING_BATCH_SIZE=8", "EMBEDDING_BATCH_MAX_WAIT_MS=150",
			fmt.Sprintf("EMBEDDING_MAX_INPUT_BYTES=%d", maxInput),
			"EMBEDDING_PREFLIGHT_INTERVAL_SECONDS=1", "EMBEDDING_PREFLIGHT_TIMEOUT_SECONDS=2",
			"EMBEDDING_PREFLIGHT_SUCCESS_TTL_SECONDS=5", "EMBEDDING_PREFLIGHT_SNOOZE_SECONDS=1",
			"EMBEDDING_RECONCILE_ENABLED=true", "EMBEDDING_RECONCILE_INTERVAL_SECONDS=1",
			"EMBEDDING_RECONCILE_RETRY_AFTER_SECONDS=1", "EMBEDDING_RECONCILE_TARGET_DEPTH=16",
			"EMBEDDING_RECONCILE_MAX_CONCURRENT=8",
			"TAXONOMY_SERVICE_URL=" + server.URL, "TAXONOMY_SERVICE_TOKEN=" + uuid.NewString(),
			"TAXONOMY_ORGANIZATION_POLICY_URL=" + server.URL + "/organization-policy",
			"TAXONOMY_ORGANIZATION_POLICY_TOKEN=" + provider.policyKey,
			"HUB_EMBEDDING_READINESS_FILE=" + filepath.Join(runDir, "embedding-ready"),
		},
	}
}

func (h *harness) start(t *testing.T, binary string) *childProcess {
	t.Helper()

	log, err := os.CreateTemp(h.runDir, binary+"-*.log")
	require.NoError(t, err)

	// Cleanup explicitly stops these processes before t.TempDir and the database disappear.
	//nolint:noctx,gosec // cleanup handles graceful shutdown of a binary from the local build
	cmd := exec.Command(filepath.Join(h.binDir, binary))
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = h.runDir, h.environment, log, log
	startErr := cmd.Start()

	require.NoError(t, log.Close())
	require.NoError(t, startErr)

	child := &childProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()

	t.Cleanup(func() {
		if err := child.stop(); err != nil {
			t.Errorf("stop %s: %v", binary, err)
		}

		if t.Failed() {
			//nolint:gosec // log.Name is a file we created under t.TempDir
			if data, readErr := os.ReadFile(log.Name()); readErr == nil {
				t.Logf("%s output:\n%s", binary, data)
			}
		}
	})

	return child
}

func (h *harness) ready(t *testing.T) bool {
	t.Helper()

	//nolint:gosec // invokes the same local worker binary with its fixed readiness argument
	cmd := exec.CommandContext(t.Context(), filepath.Join(h.binDir, "hub-worker"), "--check-embedding-readiness")
	cmd.Dir, cmd.Env = h.runDir, h.environment

	return cmd.Run() == nil
}

func (p *childProcess) requireRunning(t *testing.T) {
	t.Helper()

	select {
	case <-p.done:
		t.Fatalf("process exited before readiness: %v", p.err)
	default:
	}
}

func (p *childProcess) stop() error {
	select {
	case <-p.done:
		return p.err
	default:
	}

	_ = p.cmd.Process.Signal(syscall.SIGTERM)

	select {
	case <-p.done:
		return p.err
	case <-time.After(8 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done

		return fmt.Errorf("process did not stop before the deadline: %w", p.err)
	}
}

func (h *harness) awaitCurrent(t *testing.T, targets []models.EmbeddingTarget, model string, kind models.EmbeddingInputKind) {
	t.Helper()

	repo := repository.NewEmbeddingsRepository(h.db)

	await(t, "all acknowledged records have current vectors", func() bool {
		h.report.sampleQueue(t, h.db)

		count, err := repo.CountCurrentEmbeddingTargets(t.Context(), targets, model, kind)
		require.NoError(t, err)

		return count == len(targets)
	})
}

func (h *harness) verifyRepair(
	t *testing.T, worker *childProcess, missing []models.EmbeddingTarget, stale models.EmbeddingTarget, taxonomyModel string,
) {
	t.Helper()

	ctx := t.Context()
	// Seed failures a crashed or superseded pipeline might leave. Only the reconciler can repair
	// these fixtures, because this transaction does not create new live embedding jobs.
	transaction, err := h.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = transaction.Rollback(ctx) }()

	missingIDs := make([]uuid.UUID, len(missing))
	for index, target := range missing {
		missingIDs[index] = target.FeedbackRecordID
	}

	deleted, err := transaction.Exec(ctx, `
		DELETE FROM embeddings WHERE feedback_record_id = ANY($1) AND model = $2
	`, missingIDs, modelName)
	require.NoError(t, err)
	require.EqualValues(t, len(missing), deleted.RowsAffected())

	staled, err := transaction.Exec(ctx, `
		UPDATE embeddings SET source_hash = ''::bytea WHERE feedback_record_id = $1 AND model = $2
	`, stale.FeedbackRecordID, taxonomyModel)
	require.NoError(t, err)
	require.EqualValues(t, 1, staled.RowsAffected())

	started := time.Now()

	h.provider.startFault()
	require.NoError(t, transaction.Commit(ctx))
	await(t, "a failed batch was scheduled for retry", func() bool {
		var scheduled bool
		require.NoError(t, h.db.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE state IN ('available', 'scheduled') AND scheduled_at > now()) > 0
			       AND count(*) FILTER (WHERE state = 'running') = 0
			FROM river_job WHERE queue = $1
		`, service.EmbeddingsReconcileQueueName).Scan(&scheduled))

		return scheduled && h.provider.snapshot().RateLimitedBatches == 1
	})
	h.report.sampleQueue(t, h.db)

	require.NoError(t, worker.stop(), "graceful worker stop with scheduled repairs")
	nextWorker := h.start(t, "hub-worker")
	await(t, "worker readiness after restart", func() bool {
		nextWorker.requireRunning(t)

		return h.ready(t)
	})

	h.report.WorkerRestarts++

	h.awaitCurrent(t, missing, modelName, models.EmbeddingInputKindRaw)
	h.awaitCurrent(t, []models.EmbeddingTarget{stale}, taxonomyModel, models.EmbeddingInputKindTaxonomyTranslated)
	h.report.Recovered = len(missing) + 1
	h.report.RecoverySeconds = time.Since(started).Seconds()
	require.Zero(t, h.provider.snapshot().EarlyRetries, "a failed batch must respect Retry-After")

	staleCalls := h.provider.callsFor("synthetic repair fixture one")
	require.Contains(t, []int{3, 4}, staleCalls, "the stale vector needs one success and at most one failed attempt")

	missingCalls := make([]int, len(missing))

	for index := range missing {
		input := fixtureText(fixtureSize-len(missing)+index, fixtureSize/2)
		missingCalls[index] = h.provider.callsFor(input)
		require.Contains(t, []int{3, 4}, missingCalls[index], "one success and at most one failed request per repair")
	}

	before := h.completedSweeps(t)
	await(t, "another reconciliation sweep completed after repair", func() bool { return h.completedSweeps(t) > before })
	require.Equal(t, staleCalls, h.provider.callsFor("synthetic repair fixture one"))

	for index := range missing {
		input := fixtureText(fixtureSize-len(missing)+index, fixtureSize/2)
		require.Equal(t, missingCalls[index], h.provider.callsFor(input))
	}
}

func (h *harness) completedSweeps(t *testing.T) int {
	t.Helper()

	var count int
	require.NoError(t, h.db.QueryRow(t.Context(), `
		SELECT count(*) FROM river_job WHERE queue = $1 AND state = 'completed'
	`, service.EmbeddingReconcileQueueName).Scan(&count))

	return count
}

func await(t *testing.T, description string, check func() bool) {
	t.Helper()

	budget := time.NewTimer(phaseTimeout)
	defer budget.Stop()

	poll := time.NewTicker(pollInterval)
	defer poll.Stop()

	for !check() {
		select {
		case <-t.Context().Done():
			t.Fatalf("cancelled while waiting for %s", description)
		case <-budget.C:
			t.Fatalf("timed out waiting for %s", description)
		case <-poll.C:
		}
	}
}
