package tests

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadyDraftReviewExposesExplicitTreeRevisionOnHTTP(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-revision-wire")
	for _, path := range []string{
		"/v1/taxonomy/drafts?tenant_id=" + fixture.tenant,
		"/v1/taxonomy/drafts/" + fixture.draft.ID.String() + "?tenant_id=" + fixture.tenant,
	} {
		var review map[string]any
		requestTaxonomyJSON(t.Context(), t, http.MethodGet, fixture.harness.server.URL+path, fixture.harness.apiKey, nil, http.StatusOK, &review)
		tree, ok := review["tree"].(map[string]any)
		require.True(t, ok)
		require.Contains(t, tree, "revision", "the private preview must serialize the reviewed tree's curation revision")
		require.EqualValues(t, 2, tree["revision"])
		run := tree["run"].(map[string]any)
		require.NotContains(t, run, "curation_revision", "the legacy run wire contract remains unchanged")
	}
}
