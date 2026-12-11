package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyContextAppliesWholeSnapshotsAndRejectsStaleOrConflictingDelivery(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-delivery").TenantID
	cleanupTaxonomyContextTenant(t, harness, tenantID)
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	readURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/context", url.Values{"tenant_id": {tenantID}})

	var empty, applied, replay, read map[string]any
	requestTaxonomyJSON(ctx, t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &empty)
	require.Zero(t, empty["configuration_revision"])
	require.Nil(t, empty["graph_id"])

	input := map[string]any{
		"tenant_id": tenantID, "configuration_revision": 1, "graph_id": "graph-a", "graph_revision": 7,
		"document": map[string]any{"schemaVersion": 1, "sections": []any{
			map[string]any{"id": "product", "name": "Product", "description": "Business context", "items": []any{
				map[string]any{"id": "accounts", "name": "Accounts", "description": "Customer sign-in"},
			}},
		}},
	}
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &applied)
	wantedDocument, err := json.Marshal(input["document"])
	require.NoError(t, err)
	actualDocument, err := json.Marshal(applied["document"])
	require.NoError(t, err)
	require.JSONEq(t, string(wantedDocument), string(actualDocument))
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &replay)
	require.Equal(t, applied, replay)
	requestTaxonomyJSON(ctx, t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &read)
	require.Equal(t, applied, read)
	require.Equal(t, "graph-a", read["graph_id"])
	require.Equal(t, 7, int(read["graph_revision"].(float64)))

	input["graph_id"] = "different-graph"
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusConflict, nil)
	input["configuration_revision"] = 2
	input["graph_revision"] = 1
	input["document"] = map[string]any{"schemaVersion": 1, "sections": []any{}}
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &applied)
	require.Equal(t, "different-graph", applied["graph_id"])
	require.NotEqual(t, read["content_hash"], applied["content_hash"])

	input["configuration_revision"] = 1
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusConflict, nil)
	requestTaxonomyJSON(ctx, t, http.MethodGet, readURL, harness.apiKey, nil, http.StatusOK, &read)
	require.Equal(t, applied, read)

	foreignURL := taxonomyURL(harness.server.URL, "/v1/taxonomy/context", url.Values{"tenant_id": {tenantID + "-other"}})
	requestTaxonomyJSON(ctx, t, http.MethodGet, foreignURL, harness.apiKey, nil, http.StatusOK, &empty)
	require.Nil(t, empty["graph_id"])
	require.Zero(t, empty["configuration_revision"])
}

func TestTaxonomyContextCannotRewriteAnAppliedGraphRevision(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-immutable").TenantID
	cleanupTaxonomyContextTenant(t, harness, tenantID)
	endpoint := harness.server.URL + "/v1/taxonomy/context"
	input := contextDeliveryInput(tenantID, contextDocument(1, 0))

	var before, after map[string]any
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &before)
	input["configuration_revision"] = 2
	input["document"] = contextDocument(0, 0)
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusConflict, nil)
	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/context",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &after)
	require.Equal(t, before, after)
}

func contextDocument(sections, items int) map[string]any {
	rows := make([]any, 0, sections)
	for section := range sections {
		children := make([]any, 0, items)
		for item := range items {
			children = append(children, map[string]any{
				"id":   "i-" + strconv.Itoa(section) + "-" + strconv.Itoa(item),
				"name": "Item", "description": "",
			})
		}

		rows = append(rows, map[string]any{"id": "s-" + strconv.Itoa(section), "name": "Section", "description": "", "items": children})
	}

	return map[string]any{"schemaVersion": 1, "sections": rows}
}

func contextDeliveryInput(tenantID string, document map[string]any) map[string]any {
	return map[string]any{
		"tenant_id": tenantID, "configuration_revision": 1,
		"graph_id": "boundary-graph", "graph_revision": 1, "document": document,
	}
}

func TestTaxonomyContextValidatesWholeDocumentsAndTransportBeforePublishing(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	endpoint := harness.server.URL + "/v1/taxonomy/context"

	tests := []struct {
		name                      string
		validSections, validItems int
		alter                     func(map[string]any)
	}{
		{"sections", 100, 0, func(d map[string]any) { d["sections"] = contextDocument(101, 0)["sections"] }},
		{"items per section", 1, 100, func(d map[string]any) { d["sections"] = contextDocument(1, 101)["sections"] }},
		{"total items", 20, 100, func(d map[string]any) { d["sections"] = contextDocument(21, 100)["sections"] }},
		{"null sections", 1, 0, func(d map[string]any) { d["sections"] = nil }},
		{"unknown document identity", 1, 0, func(d map[string]any) { d["workspaceId"] = "other-workspace" }},
		{"duplicate content identity", 1, 1, func(d map[string]any) {
			section := d["sections"].([]any)[0].(map[string]any)
			section["items"].([]any)[0].(map[string]any)["id"] = section["id"]
		}},
		{"name UTF16 count", 1, 0, func(d map[string]any) {
			d["sections"].([]any)[0].(map[string]any)["name"] = strings.Repeat("😀", 101)
		}},
		{"id characters", 1, 0, func(d map[string]any) {
			d["sections"].([]any)[0].(map[string]any)["id"] = strings.Repeat("s", 101)
		}},
		{"description characters", 1, 0, func(d map[string]any) {
			d["sections"].([]any)[0].(map[string]any)["description"] = strings.Repeat("x", 8001)
		}},
		{"unknown nested grant", 1, 1, func(d map[string]any) {
			d["sections"].([]any)[0].(map[string]any)["items"].([]any)[0].(map[string]any)["grants"] = []any{}
		}},
	}
	for _, testcase := range tests {
		t.Run(testcase.name, func(t *testing.T) {
			ctx := t.Context()
			tenantID := uniqueDirectoryTaxonomyScope("context-validation").TenantID
			cleanupTaxonomyContextTenant(t, harness, tenantID)

			document := contextDocument(testcase.validSections, testcase.validItems)
			if testcase.validSections > 0 {
				section := document["sections"].([]any)[0].(map[string]any)
				section["id"] = strings.Repeat("s", 100)
				section["name"] = strings.Repeat("😀", 100)
				section["description"] = strings.Repeat("x", 8000)
			}

			input := contextDeliveryInput(tenantID, document)

			var before, after map[string]any
			requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &before)
			input["configuration_revision"], input["graph_revision"] = 2, 2

			testcase.alter(document)
			requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusBadRequest, nil)
			requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/context",
				url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &after)
			require.Equal(t, before, after)
		})
	}

	input := contextDeliveryInput(uniqueDirectoryTaxonomyScope("context-transport").TenantID, contextDocument(0, 0))
	input["oversize"] = strings.Repeat("x", 1<<20)
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusRequestEntityTooLarge, nil)

	// ASCII payloads have the same byte length regardless of object field ordering in either encoder.
	document := contextDocument(1, 33)

	items := document["sections"].([]any)[0].(map[string]any)["items"].([]any)
	for _, item := range items[:32] {
		item.(map[string]any)["description"] = strings.Repeat("x", 8000)
	}

	encoded, err := json.Marshal(document)
	require.NoError(t, err)

	padding := 262144 - len(encoded)
	require.Positive(t, padding)
	require.LessOrEqual(t, padding, 8000)
	items[32].(map[string]any)["description"] = strings.Repeat("x", padding)
	byteTenant := uniqueDirectoryTaxonomyScope("context-byte-limit").TenantID
	cleanupTaxonomyContextTenant(t, harness, byteTenant)
	input = contextDeliveryInput(byteTenant, document)
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, nil)

	items[32].(map[string]any)["description"] = strings.Repeat("x", padding+1)
	input["configuration_revision"], input["graph_revision"] = 2, 2
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusBadRequest, nil)
}

func TestTaxonomyContextRejectsMalformedUnicodeWithoutRejectingLiteralReplacementCharacters(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	tenantID := uniqueDirectoryTaxonomyScope("context-unicode").TenantID
	cleanupTaxonomyContextTenant(t, harness, tenantID)
	input := contextDeliveryInput(tenantID, contextDocument(1, 0))

	var initial, after map[string]any

	endpoint := harness.server.URL + "/v1/taxonomy/context"
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &initial)
	input["configuration_revision"], input["graph_revision"] = 2, 2
	payload, err := json.Marshal(input)
	require.NoError(t, err)

	for _, invalid := range [][]byte{{0xff}, []byte(`\ud800`)} {
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodPut, endpoint,
			bytes.NewReader(bytes.Replace(payload, []byte("Section"), invalid, 1)))
		require.NoError(t, requestErr)
		request.Header.Set("Authorization", "Bearer "+harness.apiKey)
		request.Header.Set("Content-Type", "application/json")
		response, sendErr := http.DefaultClient.Do(request)
		require.NoError(t, sendErr)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusBadRequest, response.StatusCode)
	}

	requestTaxonomyJSON(ctx, t, http.MethodGet, taxonomyURL(harness.server.URL, "/v1/taxonomy/context",
		url.Values{"tenant_id": {tenantID}}), harness.apiKey, nil, http.StatusOK, &after)
	require.Equal(t, initial, after)

	input["document"].(map[string]any)["sections"].([]any)[0].(map[string]any)["name"] = "Literal � character"
	requestTaxonomyJSON(ctx, t, http.MethodPut, endpoint, harness.apiKey, input, http.StatusOK, &after)
	require.Equal(t, "Literal � character", after["document"].(map[string]any)["sections"].([]any)[0].(map[string]any)["name"])
}

func TestTaxonomyContextCanonicalByteBudgetUsesUTF8Content(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	document := contextDocument(1, 32)

	items := document["sections"].([]any)[0].(map[string]any)["items"].([]any)
	for _, item := range items {
		// 192000 UTF-8 bytes plus metadata fit the document budget. JavaScript escaping would
		// double this text; it must not make a valid Formbricks JSON document undeliverable.
		item.(map[string]any)["description"] = strings.Repeat("\u2028", 2000)
	}

	var applied map[string]any
	requestTaxonomyJSON(t.Context(), t, http.MethodPut, harness.server.URL+"/v1/taxonomy/context", harness.apiKey,
		contextDeliveryInput(uniqueDirectoryTaxonomyScope("context-utf8-bytes").TenantID, document), http.StatusOK, &applied)
	appliedSection := applied["document"].(map[string]any)["sections"].([]any)[0].(map[string]any)
	appliedItem := appliedSection["items"].([]any)[0].(map[string]any)
	require.Equal(t, strings.Repeat("\u2028", 2000), appliedItem["description"])
}
