package embeddingharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/formbricks/hub/internal/api/handlers"
	"github.com/formbricks/hub/internal/models"
)

const (
	recordsPath = "/v1/feedback-records"
	searchPath  = recordsPath + "/search/semantic"
)

type observations struct {
	mu       sync.Mutex
	failures int
	latency  []time.Duration
}

type requestSummary struct {
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	P99MS    float64 `json:"p99_ms"`
}

type runReport struct {
	Fixture          string         `json:"fixture"`
	Passed           bool           `json:"passed"`
	Accepted         int            `json:"accepted"`
	Current          int            `json:"current"`
	TaxonomyCurrent  int            `json:"taxonomy_current"`
	Ingest           requestSummary `json:"ingest"`
	Search           requestSummary `json:"search"`
	TrafficSeconds   float64        `json:"traffic_seconds"`
	RecordsPerSecond float64        `json:"records_per_second"`
	DrainSeconds     float64        `json:"drain_seconds"`
	PeakQueueDepth   int            `json:"sampled_peak_queue_depth"`
	PeakJobAge       float64        `json:"sampled_peak_job_age_seconds"`
	WorkerRestarts   int            `json:"worker_restarts"`
	Recovered        int            `json:"recovered_fixtures"`
	RecoverySeconds  float64        `json:"recovery_seconds"`
	Provider         providerStats  `json:"provider"`
}

func (h *harness) traffic(t *testing.T, anchors []uuid.UUID) []models.EmbeddingTarget {
	t.Helper()

	group, ctx := errgroup.WithContext(t.Context())
	group.SetLimit(8)

	var ingests, searches observations

	tenants := h.provider.tenants
	records := make([]models.EmbeddingTarget, fixtureSize)
	finish := make(chan struct{})
	searchErr := make(chan error, 1)
	started := time.Now()

	go func() {
		searchErr <- h.searchDuringIngest(t.Context(), tenants, anchors, finish, &searches)
	}()

	// Begin with a paced stream. Then add a burst from the busier tenant, which forces the
	// provider's microbatch route even though the steady stream may send partial batches.
	for index := range fixtureSize {
		if index < fixtureSize/2 {
			time.Sleep(10 * time.Millisecond)
		}

		group.Go(func() error {
			start := time.Now()
			tenant := tenants[0]

			if index%5 == 0 {
				tenant = tenants[1]
			}

			text := fixtureText(index, fixtureSize/2)
			id, err := h.create(ctx, tenant, text)
			ingests.observe(start, err)

			records[index] = models.EmbeddingTarget{FeedbackRecordID: id, TenantID: tenant}

			return err
		})
	}

	ingestErr := group.Wait()

	close(finish)

	queryErr := <-searchErr

	h.report.TrafficSeconds = time.Since(started).Seconds()
	h.report.Ingest, h.report.Search = ingests.summary(), searches.summary()
	h.report.Accepted = h.report.Ingest.Requests - h.report.Ingest.Errors
	h.report.RecordsPerSecond = float64(h.report.Accepted) / h.report.TrafficSeconds

	require.NoError(t, ingestErr)
	require.NoError(t, queryErr)
	require.Positive(t, h.report.Search.Requests)

	return records
}

func fixtureText(index, burstStart int) string {
	//nolint:gosmopolitan // multilingual input is part of the versioned fixture
	text := fmt.Sprintf("synthetic feedback %04d. Gracias. 日本語。", index)
	if index >= burstStart {
		text = rateLimitInput + text
	}

	if index%32 == 0 {
		text += " " + strings.Repeat("é", maxInput/2)
	}

	return text
}

func (h *harness) searchDuringIngest(
	ctx context.Context, tenants [2]string, anchors []uuid.UUID, finish <-chan struct{}, metrics *observations,
) error {
	ticker := time.NewTicker(35 * time.Millisecond)
	defer ticker.Stop()

	for index := 0; ; index++ {
		tenant := index % len(tenants)
		start := time.Now()
		err := h.search(ctx, tenants[tenant], uuid.Nil, anchors[1-tenant])
		metrics.observe(start, err)

		if err != nil {
			return err
		}

		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("concurrent search: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (h *harness) healthy(ctx context.Context) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, h.apiURL+"/health", nil)
	if err != nil {
		return false
	}

	response, err := h.http.Do(request)
	if err != nil {
		return false
	}

	defer func() { _ = response.Body.Close() }()

	return response.StatusCode == http.StatusOK
}

func (h *harness) create(ctx context.Context, tenant, text string) (uuid.UUID, error) {
	var record models.FeedbackRecord

	err := h.post(ctx, recordsPath, models.CreateFeedbackRecordRequest{
		SourceType: "formbricks", FieldID: "embedding-harness", FieldType: models.FieldTypeText,
		ValueText: &text, TenantID: tenant, SubmissionID: uuid.NewString(),
	}, http.StatusCreated, &record)
	if err != nil {
		return uuid.Nil, err
	}

	if record.ID == uuid.Nil || record.TenantID != tenant {
		return uuid.Nil, errors.New("create returned an invalid record or unexpected tenant")
	}

	return record.ID, nil
}

func (h *harness) search(ctx context.Context, tenant string, want, forbidden uuid.UUID) error {
	var result handlers.SemanticSearchResponse

	err := h.post(ctx, searchPath, handlers.SemanticSearchRequest{
		Query: "synthetic product feedback", TenantID: tenant,
	}, http.StatusOK, &result)
	if err != nil {
		return err
	}

	found := false

	for _, item := range result.Data {
		if item.FeedbackRecordID == forbidden {
			return errors.New("semantic search returned the other tenant's fixture")
		}

		found = found || item.FeedbackRecordID == want
	}

	if len(result.Data) == 0 || (want != uuid.Nil && !found) {
		return errors.New("semantic search did not return the expected fixture")
	}

	return nil
}

func (h *harness) post(ctx context.Context, path string, payload any, expected int, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("construct request: %w", err)
	}

	request.Header.Set("Authorization", "Bearer "+h.apiKey)
	request.Header.Set("Content-Type", "application/json")

	response, err := h.http.Do(request)
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != expected {
		return fmt.Errorf("POST %s returned %d, expected %d", path, response.StatusCode, expected)
	}

	if err := json.NewDecoder(response.Body).Decode(result); err != nil {
		return fmt.Errorf("decode POST %s response: %w", path, err)
	}

	return nil
}

func (o *observations) observe(start time.Time, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.latency = append(o.latency, time.Since(start))
	if err != nil {
		o.failures++
	}
}

func (o *observations) summary() requestSummary {
	slices.Sort(o.latency)

	return requestSummary{
		Requests: len(o.latency), Errors: o.failures,
		P50MS: percentile(o.latency, 0.50), P95MS: percentile(o.latency, 0.95), P99MS: percentile(o.latency, 0.99),
	}
}

func percentile(sorted []time.Duration, fraction float64) float64 {
	if len(sorted) == 0 {
		return 0
	}

	index := int(math.Ceil(float64(len(sorted))*fraction)) - 1

	return float64(sorted[index]) / float64(time.Millisecond)
}

func (r *runReport) sampleQueue(t *testing.T, db *pgxpool.Pool) int {
	t.Helper()

	var depth int

	var age float64
	require.NoError(t, db.QueryRow(t.Context(), `
		SELECT count(*), COALESCE(EXTRACT(EPOCH FROM (now() - min(created_at))), 0)::float8
		FROM river_job
		WHERE kind = 'feedback_embedding' AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
	`).Scan(&depth, &age))
	r.PeakQueueDepth = max(r.PeakQueueDepth, depth)
	r.PeakJobAge = max(r.PeakJobAge, age)

	return depth
}

func (r *runReport) writeOnCleanup(t *testing.T, provider *syntheticProvider) {
	t.Helper()

	t.Cleanup(func() {
		r.Fixture, r.Passed, r.Provider = "embedding-harness-v1", !t.Failed(), provider.snapshot()

		data, err := json.MarshalIndent(r, "", "  ")
		require.NoError(t, err)
		t.Logf("embedding harness report:\n%s", data)

		if path := os.Getenv("HUB_EMBEDDING_HARNESS_REPORT"); path != "" {
			//nolint:gosec // the caller explicitly supplies the local report destination
			require.NoError(t, os.WriteFile(path, append(data, '\n'), 0o600))
		}
	})
}
