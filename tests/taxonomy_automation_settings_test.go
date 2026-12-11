package tests

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyAutomationRequiresExplicitTenantSetting(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	tenant := uniqueDirectoryTaxonomyScope("automation-policy").TenantID
	foreign := uniqueDirectoryTaxonomyScope("other-policy").TenantID

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := harness.db.Exec(ctx, `DELETE FROM tenant_settings WHERE tenant_id=ANY($1)`, []string{tenant, foreign})
		require.NoError(t, err)
	})

	endpoint := harness.server.URL + "/v1/tenants/" + url.PathEscape(tenant) + "/settings"

	var initial struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &initial)
	require.NotContains(t, initial.Settings, "taxonomy_automation_enabled", "automation defaults to disabled")

	var enabled struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey,
		map[string]any{
			"taxonomy_automation_enabled":             true,
			"target_language":                         "de-DE",
			"taxonomy_automation_expected_updated_at": nil,
		}, http.StatusOK, &enabled)
	require.Equal(t, true, enabled.Settings["taxonomy_automation_enabled"])
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey,
		map[string]any{"taxonomy_automation_expected_updated_at": currentAutomationTimestamp(t.Context(), t, endpoint, harness.apiKey)},
		http.StatusBadRequest, nil)

	var retained struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &retained)
	require.Equal(t, true, retained.Settings["taxonomy_automation_enabled"], "timestamp-only PUT must not clear automation")

	var patched struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey,
		map[string]any{"sentiment_enabled": false}, http.StatusOK, &patched)
	require.Equal(t, true, patched.Settings["taxonomy_automation_enabled"], "an unrelated patch preserves automation policy")

	var cleared struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey,
		map[string]any{
			"taxonomy_automation_enabled":             nil,
			"taxonomy_automation_expected_updated_at": currentAutomationTimestamp(t.Context(), t, endpoint, harness.apiKey),
		}, http.StatusOK, &cleared)
	require.NotContains(t, cleared.Settings, "taxonomy_automation_enabled")
	require.Equal(t, "de-DE", cleared.Settings["target_language"])

	foreignURL := harness.server.URL + "/v1/tenants/" + url.PathEscape(foreign) + "/settings"
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, foreignURL, harness.apiKey,
		map[string]any{"taxonomy_automation_enabled": true, "taxonomy_automation_expected_updated_at": nil}, http.StatusOK, nil)

	var unchanged struct {
		Settings map[string]any `json:"settings"`
	}
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, harness.apiKey, nil, http.StatusOK, &unchanged)
	require.NotContains(t, unchanged.Settings, "taxonomy_automation_enabled")
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch, endpoint, harness.apiKey,
		map[string]any{"taxonomy_automation_enabled": "true"}, http.StatusBadRequest, nil)
}
