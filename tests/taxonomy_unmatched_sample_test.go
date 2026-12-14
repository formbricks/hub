package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestDiscoveryUnmatchedPriorityRequiresTheFrozenOriginalHash(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "sample-current-unmatched")
	current, changed, recent := uuid.New(), uuid.New(), uuid.New()
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO feedback_records
 (id,tenant_id,source_type,source_id,field_id,field_type,value_text,submission_id,created_at) VALUES
 ($2,$1,'api','sample','feedback','text','Current unmatched','current','2020-01-01'),
 ($3,$1,'api','sample','feedback','text','Corrected original','changed','2020-01-02'),
 ($4,$1,'api','sample','feedback','text','Recent unprocessed','recent','2030-01-01')`, fixture.tenant, current, changed, recent)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state) VALUES
 ($1,$2,$3,encode(sha256(convert_to('Current unmatched','UTF8')),'hex'),'completed'),
 ($1,$2,$4,encode(sha256(convert_to('Previous original','UTF8')),'hex'),'completed')`,
		fixture.tree.runID, fixture.tenant, current, changed)
	require.NoError(t, err)
	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "analyst", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	var prioritized uuid.UUID

	err = fixture.harness.db.QueryRow(t.Context(), `SELECT feedback_record_id FROM taxonomy_discovery_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND position=2`, fixture.tenant, job.ID).Scan(&prioritized)
	require.NoError(t, err)
	require.Equal(t, current, prioritized, "the unmatched lane must not prioritize a result for a superseded original")
	batch, err := fixture.jobs.ClaimDiscoveryBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Request.Records, 3, "corrected originals remain eligible in recent/diverse discovery")
}
