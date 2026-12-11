package tests

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyAdmissionSnapshotIdentitySurvivesPreAdoptionFailure(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-before-adoption")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_runs SET exclusions_adopted_at=NULL WHERE id=$1`, fixture.tree.runID)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes
SET removed_at=clock_timestamp(),original_label=repeat('x',$3) WHERE run_id=$1 AND id=$2`,
		fixture.tree.runID, fixture.tree.leafID, models.MaxTaxonomyExclusionBytes+1)
	require.NoError(t, err)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_node_events
(tenant_id,scope_type,source_type,source_id,field_id,run_id,node_id,event_type,actor_id,old_value,new_value)
SELECT tenant_id,scope_type,source_type,source_id,field_id,id,$2,'soft_remove','standards','{}'::jsonb,'{}'::jsonb
FROM taxonomy_runs WHERE id=$1`, fixture.tree.runID, fixture.tree.leafID)
	require.NoError(t, err)
	_, failed := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.Error(t, failed)

	var observed *huberrors.TaxonomyAdmissionError
	require.ErrorAs(t, failed, &observed, "an adoption failure after reading runA must retain runA identity")
	require.Equal(t, fixture.tree.runID, observed.RunID)
}

func TestTaxonomyAdmissionSnapshotIdentitySurvivesStoredContextFailure(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-context-error")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := fixture.harness.db.Exec(ctx, `DELETE FROM taxonomy_applied_contexts WHERE tenant_id=$1`, fixture.tenant)
		require.NoError(t, err)
	})
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO
taxonomy_applied_contexts(tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash)
VALUES($1,1,'synthetic-context',1,
'{"schemaVersion":2,"sections":[],"private":"synthetic-private-context"}'::jsonb,repeat('0',64))`,
		fixture.tenant)
	require.NoError(t, err)
	_, failed := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.Error(t, failed)

	var observed *huberrors.TaxonomyAdmissionError
	require.ErrorAs(t, failed, &observed)
	require.Equal(t, fixture.tree.runID, observed.RunID)
	require.NotContains(t, failed.Error(), "synthetic-private-context")
}

func TestTaxonomyAdmissionSnapshotDeferralNoActiveOrUnknownRunIsNoop(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "admission-snapshot-noactive")
	setTaxonomyAutomation(t, fixture, true)
	insertIncomingRecord(t, fixture)

	for _, expected := range []uuid.UUID{uuid.Nil, uuid.New()} {
		next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, expected, 0)
		require.NoError(t, err)
		require.True(t, next.IsZero())
	}

	_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_active_runs WHERE tenant_id=$1`, fixture.tenant)
	require.NoError(t, err)
	next, err := fixture.jobs.DeferIncomingClassification(t.Context(), fixture.tenant, fixture.tree.runID, 0)
	require.NoError(t, err)
	require.True(t, next.IsZero())
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job)
	next, err = fixture.jobs.DeferIncomingClassification(t.Context(), "nonexistent-dataset", fixture.tree.runID, 0)
	require.NoError(t, err)
	require.True(t, next.IsZero())
}

func TestTaxonomyAdmissionSnapshotErrorPreservesCauseWithoutPrivateContent(t *testing.T) {
	cause := errors.New("synthetic-private-snapshot-data")
	observed := huberrors.NewTaxonomyAdmissionError(uuid.New(), cause)
	require.ErrorIs(t, observed, cause)
	require.NotContains(t, observed.Error(), cause.Error())
}
