package tests

import (
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestTaxonomyIncompleteMigrationRetainsOutcomesOnBlockedDowngrade(t *testing.T) {
	fixture := newClassificationJobFixture(t, "incomplete-down-retention")
	source, err := os.ReadFile("../migrations/051_taxonomy_record_incomplete.sql")
	require.NoError(t, err)

	parts := strings.SplitN(string(source), "-- +goose Down", 2)
	require.Len(t, parts, 2)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state,reason)
 SELECT $1,$2::varchar(255),fr.id,encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex'),
 'incomplete','provider_incomplete'
 FROM feedback_records fr WHERE tenant_id=$2 AND id=$3`, fixture.tree.runID, fixture.tenant, fixture.record)
	require.NoError(t, err)
	connection, err := fixture.harness.db.Acquire(t.Context())
	require.NoError(t, err)

	defer connection.Release()
	defer func() { _, _ = connection.Exec(t.Context(), "ROLLBACK"); _, _ = connection.Exec(t.Context(), parts[0]) }()

	_, err = connection.Exec(t.Context(), parts[1])

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "P0001", pgErr.Code)
	require.Contains(t, pgErr.Message, "retain per-original incomplete outcomes")
	_, err = connection.Exec(t.Context(), "ROLLBACK")
	require.NoError(t, err)
	read, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, "incomplete", read.Status)
	require.NotNil(t, read.Reason)
	require.Equal(t, "provider_incomplete", *read.Reason)
	// Exercise the migration's real separate transactions on one owned connection.
	_, err = connection.Exec(t.Context(), `UPDATE taxonomy_record_processing SET state='completed',reason=NULL
 WHERE tenant_id=$1
 AND feedback_record_id=$2`,
		fixture.tenant, fixture.record)
	require.NoError(t, err)
	_, err = connection.Exec(t.Context(), parts[1])
	require.NoError(t, err)
	_, err = connection.Exec(t.Context(), parts[0])
	require.NoError(t, err)
	_, err = connection.Exec(t.Context(), `UPDATE taxonomy_record_processing SET state='incomplete',reason='provider_incomplete'
 WHERE tenant_id=$1
 AND feedback_record_id=$2`,
		fixture.tenant, fixture.record)
	require.NoError(t, err)
}
