package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyContextHonorsTenantPurgeBoundary(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-purge-lock").TenantID
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	release := holdTenantWriteLock(ctx, t, harness.db, tenantID, false)
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey,
		contextDeliveryInput(tenantID, contextDocument(0, 0)), http.StatusConflict, nil)
	// A different tenant still progresses, including through the alternate delivery endpoint.
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey,
		contextDeliveryInput(tenantID+"-other", contextDocument(0, 0)), http.StatusOK, nil)
	release()
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey,
		contextDeliveryInput(tenantID, contextDocument(0, 0)), http.StatusOK, nil)
}

func TestTaxonomyContextSerializesFirstDeliveryBeforeAnyContextRowExists(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-first-delivery").TenantID
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	blocker, err := harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = blocker.Rollback(ctx) }()
	// Allow both empty-row reads but pause INSERT. The scope lock must serialize this gap;
	// SELECT FOR UPDATE alone locks nothing when a context has never been delivered.
	_, err = blocker.Exec(ctx, `LOCK TABLE taxonomy_applied_contexts IN SHARE MODE`)
	require.NoError(t, err)

	type delivery struct {
		status int
		err    error
	}

	client := &http.Client{Timeout: 30 * time.Second}
	start := func(revision int) <-chan delivery {
		input := contextDeliveryInput(tenantID, contextDocument(0, 0))
		input["configuration_revision"], input["graph_revision"] = revision, revision
		payload, marshalErr := json.Marshal(input)
		require.NoError(t, marshalErr)

		request, requestErr := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
		require.NoError(t, requestErr)
		request.Header.Set("Authorization", "Bearer "+harness.apiKey)
		request.Header.Set("Content-Type", "application/json")

		result := make(chan delivery, 1)

		go func() {
			response, sendErr := client.Do(request)
			if sendErr != nil {
				result <- delivery{err: sendErr}

				return
			}

			_, readErr := io.Copy(io.Discard, response.Body)
			closeErr := response.Body.Close()

			if readErr != nil {
				result <- delivery{err: readErr}

				return
			}

			result <- delivery{status: response.StatusCode, err: closeErr}
		}()

		return result
	}
	awaitBlocked := func(minimum int) {
		require.Eventually(t, func() bool {
			var count int

			queryErr := harness.db.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				AND (query LIKE 'INSERT INTO taxonomy_applied_contexts%' OR query LIKE 'SELECT pg_advisory_xact_lock%')`).Scan(&count)

			return queryErr == nil && count >= minimum
		}, 10*time.Second, 10*time.Millisecond)
	}
	newer := start(2)

	awaitBlocked(1)

	older := start(1)

	awaitBlocked(2)
	require.NoError(t, blocker.Commit(ctx))

	newResult, oldResult := <-newer, <-older
	require.NoError(t, newResult.err)
	require.NoError(t, oldResult.err)
	require.Equal(t, http.StatusOK, newResult.status)
	require.Equal(t, http.StatusConflict, oldResult.status)

	var snapshot map[string]any
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/context",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &snapshot)
	require.Equal(t, 2, int(snapshot["configuration_revision"].(float64)))
}
