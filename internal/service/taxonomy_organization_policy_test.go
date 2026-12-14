package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyOrganizationPolicyReadsFreshTenantScopedOptIn(t *testing.T) {
	enabled := true

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "Bearer synthetic-policy-only", r.Header.Get("Authorization"))
		assert.Equal(t, "dataset /%quoted", r.URL.Query().Get("tenant_id"))
		assert.Len(t, r.URL.Query(), 1)

		_, _ = fmt.Fprintf(w, `{"tenant_id":%q,"enabled":%t}`, "dataset /%quoted", enabled)
	}))
	defer server.Close()

	policy, err := NewTaxonomyOrganizationPolicy(server.URL, "synthetic-policy-only")
	require.NoError(t, err)
	allowed, err := policy(t.Context(), "dataset /%quoted")
	require.NoError(t, err)
	require.True(t, allowed)

	enabled = false
	allowed, err = policy(t.Context(), "dataset /%quoted")
	require.NoError(t, err)
	require.False(t, allowed)
}

func TestTaxonomyOrganizationPolicyRefusesUnavailableOrMalformedAuthority(t *testing.T) {
	for name, body := range map[string]string{
		"duplicate decision": `{"tenant_id":"dataset","enabled":false,"enabled":true}`,
		"duplicate tenant":   `{"tenant_id":"foreign","tenant_id":"dataset","enabled":true}`,
		"wrong case":         `{"TENANT_ID":"dataset","ENABLED":true}`,
		"foreign tenant":     `{"tenant_id":"foreign","enabled":true}`,
		"missing decision":   `{"tenant_id":"dataset"}`,
		"unknown member":     `{"tenant_id":"dataset","enabled":true,"extra":true}`,
		"trailing value":     `{"tenant_id":"dataset","enabled":true} {}`,
		"oversize":           strings.Repeat(" ", 4097),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()

			policy, err := NewTaxonomyOrganizationPolicy(server.URL, "synthetic-policy-only")
			require.NoError(t, err)
			allowed, err := policy(t.Context(), "dataset")
			require.ErrorIs(t, err, ErrTaxonomyOrganizationAIPaused)
			require.False(t, allowed)
		})
	}

	targetCalls := 0

	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls++ }))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	policy, err := NewTaxonomyOrganizationPolicy(redirect.URL, "synthetic-policy-only")
	require.NoError(t, err)
	allowed, err := policy(t.Context(), "dataset")
	require.ErrorIs(t, err, ErrTaxonomyOrganizationAIPaused)
	require.False(t, allowed)
	require.Zero(t, targetCalls)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	allowed, err = policy(ctx, "dataset")
	require.ErrorIs(t, err, ErrTaxonomyOrganizationAIPaused)
	require.False(t, allowed)

	for _, endpoint := range []string{
		"http://policy.example.com", "http://8.8.8.8/policy",
		"", "relative", "ftp://policy.example",
		"https://user:secret@policy.example",
		"https://policy.example?secret=value",
	} {
		_, err := NewTaxonomyOrganizationPolicy(endpoint, "synthetic-policy-only")
		require.Error(t, err)
	}

	_, err = NewTaxonomyOrganizationPolicy(target.URL, "")
	require.Error(t, err)
}

func TestLegacyTaxonomyGenerationRequiresCurrentOrganizationPolicy(t *testing.T) {
	for name, policy := range map[string]TaxonomyOrganizationPolicy{
		"missing":     nil,
		"disabled":    func(context.Context, string) (bool, error) { return false, nil },
		"unavailable": func(context.Context, string) (bool, error) { return true, ErrTaxonomyOrganizationAIPaused },
	} {
		t.Run(name, func(t *testing.T) {
			svc := NewTaxonomyService(NewTaxonomyServiceParams{Starter: successfulTaxonomyStarter{}, OrganizationPolicy: policy})
			_, err := svc.StartManualRun(t.Context(), models.CreateTaxonomyRunRequest{
				TenantID: "dataset", ScopeType: models.TaxonomyScopeTypeField,
				SourceType: "csv", SourceID: "import", FieldID: "answer",
			})
			require.ErrorIs(t, err, ErrTaxonomyOrganizationAIPaused)
		})
	}
}
