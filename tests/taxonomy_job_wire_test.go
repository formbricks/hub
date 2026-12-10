package tests

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestTaxonomyJobAndWeeklyHTTPBodiesMatchTheSDKContract(t *testing.T) {
	fixture := newClassificationJobFixture(t, "job-wire")
	raw, err := os.ReadFile("../openapi.yaml")
	require.NoError(t, err)

	type schema struct {
		Ref        string         `yaml:"$ref"`
		Properties map[string]any `yaml:"properties"`
		Required   []string       `yaml:"required"`
	}

	var spec struct {
		Components struct {
			Schemas map[string]schema `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &spec))

	for _, entry := range []struct{ path, component string }{
		{"/v1/taxonomy/jobs/" + fixture.job.ID.String(), "TaxonomyJobOutputBody"},
		{"/v1/taxonomy/weekly-additions", "TaxonomyWeeklyAdditionsOutputBody"},
	} {
		t.Run(entry.component, func(t *testing.T) {
			response := doTaxonomyRequest(t.Context(), t, http.MethodGet, fixture.harness.server.URL+entry.path+"?tenant_id="+fixture.tenant,
				fixture.harness.apiKey, nil)
			defer func() { require.NoError(t, response.Body.Close()) }()

			require.Equal(t, http.StatusOK, response.StatusCode)

			var body map[string]json.RawMessage
			require.NoError(t, json.NewDecoder(response.Body).Decode(&body))

			declared, ok := spec.Components.Schemas[entry.component]
			require.True(t, ok)

			for depth := 0; declared.Ref != "" && depth < 5; depth++ {
				declared, ok = spec.Components.Schemas[strings.TrimPrefix(declared.Ref, "#/components/schemas/")]
				require.True(t, ok)
			}

			require.NotEmpty(t, declared.Required)

			for _, field := range declared.Required {
				_, exists := body[field]
				require.True(t, exists, "missing actual HTTP field %s", field)
			}

			for field := range body {
				require.Contains(t, declared.Properties, field, "the SDK must declare every emitted field")
			}
		})
	}
}
