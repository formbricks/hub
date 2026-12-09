package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

// The Formbricks SDK receiver must use this bare Hub response; Formbricks adds its own data envelope.
func TestTaxonomyPluralAssignmentsUseTheDocumentedBareHTTPResponse(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "plural-wire")
	ctx := t.Context()
	other := addTopicBranch(ctx, t, fixture.harness.db, fixture.tree.runID, fixture.tree.rootID, "Support", "Response delays")

	record := insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "wire-contract", FieldID: "answer",
	})
	for _, topic := range []uuid.UUID{fixture.tree.leafID, other.leafID} {
		_, err := fixture.harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
   (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
   SELECT $1,$2::varchar(255),fr.id,$3,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
   FROM feedback_records fr WHERE fr.id=$4 AND fr.tenant_id=$2`, fixture.tree.runID, fixture.tenant, topic, record)
		require.NoError(t, err)
	}

	response := doTaxonomyRequest(ctx, t, http.MethodGet,
		fixture.harness.server.URL+"/v1/feedback-records/"+record.String()+"/taxonomy/assignments?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil)
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "application/json", response.Header.Get("Content-Type"))

	var body map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))

	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}

	require.ElementsMatch(t, []string{"status", "run_id", "tree_revision", "processing_state", "reason", "assignments"}, keys)

	var status string
	require.NoError(t, json.Unmarshal(body["status"], &status))
	require.Equal(t, "classified", status)

	var assignments []models.TaxonomyTopicAssignment
	require.NoError(t, json.Unmarshal(body["assignments"], &assignments))
	require.Len(t, assignments, 2)
	require.ElementsMatch(t, []uuid.UUID{fixture.tree.leafID, other.leafID}, []uuid.UUID{assignments[0].TopicID, assignments[1].TopicID})
}
