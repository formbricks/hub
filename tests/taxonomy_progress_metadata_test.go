package tests

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/jsonutil"
	"github.com/formbricks/hub/internal/models"
)

func TestRefreshProgressIsRecoverableFromPublicRunMetadata(t *testing.T) {
	fixture := newClassificationJobFixture(t, "refresh-public-progress")

	var run models.TaxonomyRun
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		fixture.harness.server.URL+"/v1/taxonomy/runs/"+fixture.tree.runID.String()+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &run)
	require.Equal(t, fixture.job.ID.String(), jsonutil.ObjectString(run.Params, "latest_public_job_id"))
	// Private generation must not replace the current public processing cursor.
	draft, err := fixture.jobs.CreateDraft(t.Context(), models.CreateTaxonomyDraftInput{
		Request: models.CreateTaxonomyDraftRequest{
			TenantID: fixture.tenant, TreeID: fixture.tree.rootID,
			ExpectedRevision: 1, ActorID: "owner", MutationID: fixture.job.ID,
		}, MinimumAnswerCount: 1,
	})
	require.NoError(t, err)

	var privateCursor *string
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT params->>'latest_public_job_id'
 FROM taxonomy_runs WHERE tenant_id=$1 AND id=$2`, fixture.tenant, draft.RunID).Scan(&privateCursor))
	require.Nil(t, privateCursor, "the private run must not carry a public processing cursor")
	setTaxonomyAutomation(t, fixture, true)
	incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, incoming)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		fixture.harness.server.URL+"/v1/taxonomy/runs/"+fixture.tree.runID.String()+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &run)
	require.Equal(t, fixture.job.ID.String(), jsonutil.ObjectString(run.Params, "latest_public_job_id"))
	require.NotEqual(t, draft.JobID.String(), jsonutil.ObjectString(run.Params, "latest_public_job_id"))
	require.NotEqual(t, incoming.ID.String(), jsonutil.ObjectString(run.Params, "latest_public_job_id"))
}
