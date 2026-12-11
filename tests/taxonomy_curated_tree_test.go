package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	apiresponse "github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

func TestCuratedTreeAdoptsExistingTopicIdentity(t *testing.T) {
	ctx := context.Background()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-tree").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	legacy := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, legacy.runID)

	var state struct {
		TreeID   uuid.UUID            `json:"tree_id"`
		Revision int64                `json:"revision"`
		Root     *models.TaxonomyNode `json:"root"`
	}
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &state)
	require.Equal(t, legacy.rootID, state.TreeID)
	require.Equal(t, int64(1), state.Revision)
	require.NotNil(t, state.Root)
	require.Equal(t, legacy.topicID, state.Root.Children[0].ID)
	require.Equal(t, "Product", state.Root.Children[0].Label)
	require.Empty(t, harness.starter.startedRunIDs(), "adopting a tree must never regenerate it")

	mutationURL := harness.server.URL + "/v1/taxonomy/topics/" + legacy.topicID.String()
	request := map[string]any{
		"tenant_id": tenantID, "actor_id": "analyst", "label": "Customer experience", "expected_revision": 1,
		"mutation_id": uuid.New(),
	}

	var renamed struct {
		Node     models.TaxonomyNode `json:"node"`
		Revision int64               `json:"revision"`
	}
	requestTaxonomyJSON(ctx, t, http.MethodPatch, mutationURL, harness.apiKey, request, http.StatusOK, &renamed)
	require.Equal(t, legacy.topicID, renamed.Node.ID)
	require.Equal(t, "Customer experience", renamed.Node.Label)
	require.Equal(t, int64(2), renamed.Revision)
	// Retrying an acknowledged rename is a no-op even though its original token is now old.
	requestTaxonomyJSON(ctx, t, http.MethodPatch, mutationURL, harness.apiKey, request, http.StatusOK, &renamed)
	require.Equal(t, int64(2), renamed.Revision)

	request["label"] = "Overwritten by stale client"
	request["mutation_id"] = uuid.New()

	stale := requestTaxonomyProblem(ctx, t, http.MethodPatch, mutationURL, harness.apiKey, request,
		http.StatusConflict, apiresponse.CodeConflict, apiresponse.ProblemTypeConflict)
	require.Contains(t, stale.Detail, "reload its current revision")
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}}),
		harness.apiKey, nil, http.StatusOK, &state)
	require.Equal(t, int64(2), state.Revision)
	require.Equal(t, legacy.rootID, state.TreeID)
	require.Equal(t, "Customer experience", state.Root.Children[0].Label)
}

func TestCuratedTreeReadKeepsLabelsAndRevisionInOneSnapshot(t *testing.T) {
	ctx := context.Background()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("curated-snapshot").TenantID
	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	legacy := seedDirectoryTree(ctx, t, harness.db, tenantID, "directory", "Revision 1", "Access")
	activateDirectoryRun(ctx, t, harness.db, tenantID, legacy.runID)
	readURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {tenantID}})
	stop := make(chan struct{})
	readErrors := make(chan error, 1)
	observed := make(chan int64, 1)

	var successfulReads atomic.Int64

	var readers sync.WaitGroup
	readers.Go(func() {
		client := &http.Client{Timeout: 5 * time.Second}

		for {
			select {
			case <-stop:
				return
			default:
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, readURL, nil)
			if err != nil {
				readErrors <- err

				return
			}

			req.Header.Set("Authorization", "Bearer "+harness.apiKey)

			response, err := client.Do(req)
			if err != nil {
				readErrors <- err

				return
			}

			var state struct {
				Revision int64                `json:"revision"`
				Root     *models.TaxonomyNode `json:"root"`
			}

			err = json.NewDecoder(response.Body).Decode(&state)
			_ = response.Body.Close()

			if err != nil {
				readErrors <- err

				return
			}

			if response.StatusCode != http.StatusOK || state.Root == nil || len(state.Root.Children) != 1 {
				readErrors <- fmt.Errorf("topic snapshot missing at HTTP %d", response.StatusCode)

				return
			}

			if state.Root.Children[0].Label != fmt.Sprintf("Revision %d", state.Revision) {
				readErrors <- fmt.Errorf("revision %d carried label %q", state.Revision, state.Root.Children[0].Label)

				return
			}

			successfulReads.Add(1)

			select {
			case observed <- state.Revision:
			default:
			}
		}
	})

	defer func() {
		close(stop)
		readers.Wait()
		require.GreaterOrEqual(t, successfulReads.Load(), int64(2), "the reader must observe the initial and a changed snapshot")

		select {
		case err := <-readErrors:
			require.NoError(t, err)
		default:
		}
	}()

	awaitRevision := func(minimum int64) {
		t.Helper()

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()

		for {
			select {
			case seen := <-observed:
				if seen >= minimum {
					return
				}
			case <-timer.C:
				t.Fatalf("concurrent reader did not observe revision %d", minimum)
			}
		}
	}
	awaitRevision(1)

	for revision := 1; revision <= 100; revision++ {
		var output map[string]any
		requestTaxonomyJSON(ctx, t, http.MethodPatch, harness.server.URL+"/v1/taxonomy/topics/"+legacy.topicID.String(),
			harness.apiKey, map[string]any{
				"tenant_id": tenantID, "actor_id": "analyst", "expected_revision": revision, "label": fmt.Sprintf("Revision %d", revision+1),
				"mutation_id": uuid.New(),
			},
			http.StatusOK, &output)

		if revision == 1 {
			awaitRevision(2)
		}
	}
}
