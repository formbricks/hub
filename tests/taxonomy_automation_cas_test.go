package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTopicAutomationRejectsStalePolicyWritesWithoutChangingOtherSettings(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("automation-cas")

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})

	var initial models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, harness.server.URL+"/v1/tenants/"+tenant+"/settings", harness.apiKey,
		map[string]any{"taxonomy_automation_enabled": true, "taxonomy_automation_expected_updated_at": nil}, http.StatusOK, &initial)
	// A second caller still expects no row. It cannot silently disable the policy just created.
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, harness.server.URL+"/v1/tenants/"+tenant+"/settings", harness.apiKey,
		map[string]any{"taxonomy_automation_enabled": false, "taxonomy_automation_expected_updated_at": nil}, http.StatusConflict, nil)

	var current models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, harness.server.URL+"/v1/tenants/"+tenant+"/settings", harness.apiKey,
		nil, http.StatusOK, &current)
	require.NotNil(t, current.Settings.TaxonomyAutomationEnabled)
	require.True(t, *current.Settings.TaxonomyAutomationEnabled)
	require.NotNil(t, current.UpdatedAt)
}

// currentAutomationTimestamp reads the comparison from the same public surface callers use.
func currentAutomationTimestamp(ctx context.Context, t *testing.T, endpoint, key string) *time.Time {
	t.Helper()

	var current models.TenantSettings
	requestTaxonomyJSON(ctx, t, http.MethodGet, endpoint, key, nil, http.StatusOK, &current)

	return current.UpdatedAt
}

func TestTopicAutomationComparisonPreservesLegacySettingsClients(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("automation-legacy-cas")
	endpoint := harness.server.URL + "/v1/tenants/" + tenant + "/settings"

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})

	var initial models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey, map[string]any{
		"taxonomy_automation_enabled":             true,
		"taxonomy_automation_expected_updated_at": nil,
	}, http.StatusOK, &initial)
	require.NotNil(t, initial.UpdatedAt)
	// An ordinary enrichment replacement must not accidentally opt out of Topic automation.
	var replacement models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, map[string]any{
		"target_language": "de-DE",
	}, http.StatusOK, &replacement)
	require.NotNil(t, replacement.Settings.TaxonomyAutomationEnabled)
	require.True(t, *replacement.Settings.TaxonomyAutomationEnabled)
	require.NotEqual(t, *initial.UpdatedAt, *replacement.UpdatedAt)
	// The old timestamp cannot overwrite either member, even in a mixed settings write.
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, map[string]any{
		"taxonomy_automation_enabled":             false,
		"target_language":                         "fr-FR",
		"taxonomy_automation_expected_updated_at": initial.UpdatedAt,
	}, http.StatusConflict, nil)

	var current models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &current)
	require.Equal(t, "de-DE", current.Settings.TargetLanguage)
	require.True(t, *current.Settings.TaxonomyAutomationEnabled)
	// Removing the member deliberately restores the disabled default with a fresh comparison.
	var cleared models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey, map[string]any{
		"taxonomy_automation_enabled":             nil,
		"taxonomy_automation_expected_updated_at": current.UpdatedAt,
	}, http.StatusOK, &cleared)
	require.Nil(t, cleared.Settings.TaxonomyAutomationEnabled)
	require.Equal(t, "de-DE", cleared.Settings.TargetLanguage)

	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		requestTaxonomyJSON(t.Context(), t, method, endpoint, harness.apiKey, map[string]any{
			"taxonomy_automation_enabled": true,
		}, http.StatusBadRequest, nil)
	}

	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		requestTaxonomyJSON(t.Context(), t, method, endpoint, harness.apiKey, map[string]any{
			"taxonomy_automation_enabled": nil,
			"target_language":             "fr-FR",
		}, http.StatusBadRequest, nil)
	}

	var unchanged models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &unchanged)
	require.Equal(t, "de-DE", unchanged.Settings.TargetLanguage)
}

func TestTopicAutomationConcurrentWritersUseOneObservedTimestamp(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := testTenantID("automation-concurrent-cas")
	endpoint := harness.server.URL + "/v1/tenants/" + tenant + "/settings"

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, tenant)
		require.NoError(t, err)
	})
	// A timestamp from a different dataset must not create an absent policy row.
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey, map[string]any{
		"taxonomy_automation_enabled":             true,
		"taxonomy_automation_expected_updated_at": "2026-01-02T03:04:05.123456Z",
	}, http.StatusConflict, nil)
	require.Nil(t, currentAutomationTimestamp(t.Context(), t, endpoint, harness.apiKey))

	var original models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey, map[string]any{
		"taxonomy_automation_enabled":             true,
		"taxonomy_automation_expected_updated_at": nil,
	}, http.StatusOK, &original)

	type outcome struct {
		status  int
		enabled bool
		err     error
	}

	start := make(chan struct{})
	outcomes := make(chan outcome, 2)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}

	for _, enabled := range []bool{false, true} {
		payload, err := json.Marshal(map[string]any{
			"taxonomy_automation_enabled":             enabled,
			"taxonomy_automation_expected_updated_at": original.UpdatedAt,
		})
		require.NoError(t, err)

		go func() {
			<-start

			request, requestErr := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
			if requestErr != nil {
				outcomes <- outcome{err: requestErr}

				return
			}

			request.Header.Set("Authorization", "Bearer "+harness.apiKey)
			request.Header.Set("Content-Type", "application/json")

			response, responseErr := client.Do(request)
			if responseErr != nil {
				outcomes <- outcome{err: responseErr}

				return
			}

			_, readErr := io.Copy(io.Discard, response.Body)
			closeErr := response.Body.Close()

			if readErr != nil {
				outcomes <- outcome{err: readErr}

				return
			}

			outcomes <- outcome{status: response.StatusCode, enabled: enabled, err: closeErr}
		}()
	}

	close(start)

	first, second := <-outcomes, <-outcomes
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	statuses := []int{first.status, second.status}
	slices.Sort(statuses)
	require.Equal(t, []int{http.StatusOK, http.StatusConflict}, statuses)

	winner := first
	if second.status == http.StatusOK {
		winner = second
	}

	var current models.TenantSettings
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &current)
	require.Equal(t, winner.enabled, *current.Settings.TaxonomyAutomationEnabled)
	require.NotEqual(t, *original.UpdatedAt, *current.UpdatedAt)
}
