package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestTaxonomyContextHonorsTenantPurgeBoundary(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-purge-lock").TenantID
	cleanupTaxonomyContextTenant(t, harness, tenantID)
	cleanupTaxonomyContextTenant(t, harness, tenantID+"-other")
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

	// Two API connections suffice; the blocking transaction also observes its own lock graph.
	applicationName := "context-first-" + uuid.NewString()

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabaseURL
	}

	parsed, err := url.Parse(databaseURL)
	require.NoError(t, err)

	parameters := parsed.Query()
	parameters.Set("application_name", applicationName)
	parsed.RawQuery = parameters.Encode()
	t.Setenv("DATABASE_URL", parsed.String())
	t.Setenv("DATABASE_MAX_CONNS", "2")
	t.Setenv("DATABASE_MIN_CONNS", "0")
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-first-delivery").TenantID

	require.Equal(t, applicationName, harness.db.Config().ConnConfig.RuntimeParams["application_name"])
	require.EqualValues(t, 2, harness.db.Config().MaxConns)
	cleanupTaxonomyContextTenant(t, harness, tenantID)
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	blockerConfig := harness.db.Config().ConnConfig.Copy()
	blockerConfig.RuntimeParams["application_name"] = applicationName + "-blocker"
	connection, err := pgx.ConnectConfig(ctx, blockerConfig)
	require.NoError(t, err)

	defer func() { _ = connection.Close(context.WithoutCancel(ctx)) }()

	blocker, err := connection.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()

	_, err = blocker.Exec(ctx, `LOCK TABLE taxonomy_applied_contexts IN SHARE MODE`)
	require.NoError(t, err)

	var blockerPID int
	require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))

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
	newer := start(2)

	var newerPID int

	require.Eventually(t, func() bool {
		// Activity snapshots are cached within a transaction, so refresh the
		// observer without releasing its table lock or needing another pool slot.
		_, clearErr := blocker.Exec(ctx, `SELECT pg_stat_clear_snapshot()`)
		if clearErr != nil {
			return false
		}

		queryErr := blocker.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
 WHERE application_name=$1 AND $2=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock'
 AND query LIKE 'INSERT INTO taxonomy_applied_contexts%'`, applicationName, blockerPID).Scan(&newerPID)

		return queryErr == nil
	}, 3*time.Second, 10*time.Millisecond)

	older := start(1)

	require.Eventually(t, func() bool {
		_, clearErr := blocker.Exec(ctx, `SELECT pg_stat_clear_snapshot()`)
		if clearErr != nil {
			return false
		}

		var waiting bool

		queryErr := blocker.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE application_name=$1 AND $2=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock')`, applicationName, newerPID).Scan(&waiting)

		return queryErr == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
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
