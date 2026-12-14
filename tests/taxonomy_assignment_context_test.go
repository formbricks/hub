package tests

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyVerifiedAssignmentsRetainUnavailableContextAttribution(t *testing.T) {
	ctx := t.Context()
	db := taxonomyTestDB(t)
	tenant := uniqueDirectoryTaxonomyScope("assignment-context").TenantID
	cleanupTaxonomyTenant(ctx, t, db, tenant)
	live := seedDirectoryTree(ctx, t, db, tenant, "directory", "Product", "Access")
	_, err := db.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id) VALUES($1,'directory','','','',$2)`, tenant, live.runID)
	require.NoError(t, err)

	repo := repository.NewTaxonomyRepository(db)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("Login was confusing")))

	for _, entry := range []struct {
		name     string
		graph    *string
		revision int64
	}{
		{"no applied graph", nil, 0},
		{"assigned but unsynchronized", new("assigned-graph"), 0},
		{"complete applied context", new("applied-graph"), 4},
	} {
		t.Run(entry.name, func(t *testing.T) {
			record := insertScopeFeedbackRecord(ctx, t, db, models.TaxonomyScope{
				TenantID: tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
			})
			_, writeErr := db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
    (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,
     matched_tree_revision,graph_id,context_revision,provider,model)
    VALUES($1,$2,$3,$4,'verified',$5,'[{"start":0,"end":5}]'::jsonb,1,$6,$7,'fixture-provider','fixture-model')`,
				live.runID, tenant, record, live.topicID, hash, entry.graph, entry.revision)
			require.NoError(t, writeErr)

			result, readErr := repo.GetFeedbackRecordTopicAssignments(ctx, record, tenant)
			require.NoError(t, readErr)
			require.Equal(t, "classified", result.Status)
			require.Len(t, result.Assignments, 1)
			require.Equal(t, "verified", result.Assignments[0].Provenance)
			require.Equal(t, entry.graph, result.Assignments[0].GraphID)
			require.NotNil(t, result.Assignments[0].ContextRevision)
			require.Equal(t, entry.revision, *result.Assignments[0].ContextRevision)

			for _, bad := range []struct {
				graph    any
				revision any
			}{{nil, 1}, {"", 0}, {"graph", -1}, {nil, nil}} {
				_, badErr := db.Exec(ctx, `UPDATE taxonomy_topic_assignments SET graph_id=$4,context_revision=$5
     WHERE run_id=$1 AND tenant_id=$2 AND feedback_record_id=$3`, live.runID, tenant, record, bad.graph, bad.revision)

				var pgErr *pgconn.PgError
				require.ErrorAs(t, badErr, &pgErr)
				require.Equal(t, "23514", pgErr.Code)
				require.Equal(t, "taxonomy_topic_assignments_provenance_fields", pgErr.ConstraintName)
			}
		})
	}
}
