package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyHistorySnapshotDoesNotWaitForTranslationWriter(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "history-translation-lock")
	record := insertIncomingRecord(t, fixture)
	writer, err := fixture.harness.db.Begin(t.Context())
	require.NoError(t, err)

	defer func() { _ = writer.Rollback(context.Background()) }()

	_, err = writer.Exec(t.Context(), `UPDATE feedback_records SET value_text_translated='Translated display text'
 WHERE tenant_id=$1
 AND id=$2`,
		fixture.tenant, record)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	job, err := fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "manager", MutationID: uuid.New(),
	})
	require.NoError(t, err, "a historical manifest must not share-lock unrelated enrichment writes")
	require.EqualValues(t, 1, job.RecordCount)
	require.NoError(t, writer.Commit(t.Context()))
}
