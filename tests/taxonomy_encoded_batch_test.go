package tests

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomySplitsEncodedDiscoveryAndClassificationBeforeChargingDeferredOriginals(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "encoded-batch")
	records := make([]uuid.UUID, 0, 32)

	for range 32 {
		record := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "encoded", FieldID: "feedback",
		})
		// Each original fits the byte limit; JSON escaping makes a 32-original envelope exceed 16 MiB.
		_, err := fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text=$3 WHERE tenant_id=$1 AND id=$2`,
			fixture.tenant, record, "Original "+strings.Repeat("\x01", 100000))
		require.NoError(t, err)

		records = append(records, record)
	}

	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "analyst", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	seen := map[string]map[uuid.UUID]int{"/v1/discover": {}, "/v1/classify": {}}
	calls := map[string]int{}
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, readErr := io.ReadAll(request.Body)
		if !assert.NoError(t, readErr) {
			return
		}

		assert.LessOrEqual(t, len(raw), 16*1024*1024)

		calls[request.URL.Path]++

		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.Unmarshal(raw, &input)) {
			return
		}

		for _, record := range input.Records {
			seen[request.URL.Path][record.ID]++
		}

		if request.URL.Path == "/v1/discover" {
			assert.NoError(t, json.NewEncoder(writer).Encode(completedDiscovery(input)))
		} else {
			assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input.TaxonomyClassifyRequest, fixture)))
		}
	}))

	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)

	finished := false
	for attempt := 0; attempt < 6 && !finished; attempt++ {
		finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, job.ID)
		require.NoError(t, err)
	}

	require.True(t, finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.EqualValues(t, 32, status.CompletedCount)
	require.EqualValues(t, 32, status.DiscoveryCompletedCount)
	require.Zero(t, status.FailedCount)
	require.EqualValues(t, 4, status.Budget.ComputeBatches)

	for _, path := range []string{"/v1/discover", "/v1/classify"} {
		require.Equal(t, 2, calls[path])
		require.Len(t, seen[path], 32)

		for _, record := range records {
			require.Equal(t, 1, seen[path][record], "a deferred original must have exactly one provider attempt")
		}
	}

	for _, table := range []string{"taxonomy_discovery_inputs", "taxonomy_classification_inputs"} {
		var total, incorrectlyCharged int

		err := fixture.harness.db.QueryRow(t.Context(), "SELECT count(*),count(*) FILTER(WHERE attempts<>1) FROM "+table+
			" WHERE tenant_id=$1 AND job_id=$2", fixture.tenant, job.ID).Scan(&total, &incorrectlyCharged)
		require.NoError(t, err)
		require.Equal(t, 32, total)
		require.Zero(t, incorrectlyCharged, "only the originals actually dispatched may consume an attempt")
	}
}
