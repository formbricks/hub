package tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestRemovalRejectsEncodedHistoryThatCannotFitBesideTheSupportedContextAndOriginal(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "removal-encoded-history")
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_node_events
 (tenant_id,scope_type,source_type,source_id,field_id,run_id,node_id,event_type,actor_id,old_value,new_value)
 SELECT $1,'directory','','','',$2,$3,'rename','previous-manager',jsonb_build_object('label',
 'Previous '||number||repeat(chr(1),500)),'{}'::jsonb FROM generate_series(1,5000) number`,
		fixture.tenant, fixture.tree.runID, fixture.tree.topicID)
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodDelete,
		fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(), fixture.harness.apiKey,
		map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "analyst", "expected_revision": 1, "mutation_id": uuid.New(),
		}, http.StatusBadRequest, nil)

	var current models.TaxonomyTopicsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		taxonomyURL(fixture.harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {fixture.tenant}}),
		fixture.harness.apiKey, nil, http.StatusOK, &current)
	require.EqualValues(t, 1, current.Revision)
	require.Len(t, current.Root.Children, 1)
	require.Equal(t, fixture.tree.topicID, current.Root.Children[0].ID)

	var exclusions int

	err = fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_topic_exclusions WHERE tenant_id=$1 AND run_id=$2`,
		fixture.tenant, fixture.tree.runID).Scan(&exclusions)
	require.NoError(t, err)
	require.Zero(t, exclusions)
}
