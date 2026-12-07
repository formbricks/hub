package tests

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

// The relational schema is the public seam for tenant-scoped references, provenance and physical erasure.
func TestTaxonomyAssignmentSchemaRejectsCrossScopeAndInventedLegacyEvidence(t *testing.T) {
	ctx := t.Context()
	db := taxonomyTestDB(t)
	tenantID := uniqueDirectoryTaxonomyScope("assignment-schema").TenantID
	otherTenant := uniqueDirectoryTaxonomyScope("assignment-schema-other").TenantID

	cleanupTaxonomyTenant(ctx, t, db, tenantID)
	cleanupTaxonomyTenant(ctx, t, db, otherTenant)
	live := seedDirectoryTree(ctx, t, db, tenantID, "directory", "Product", "Access")
	otherTree := seedDirectoryTree(ctx, t, db, tenantID, "directory", "Other", "Private")
	ownRecord := insertScopeFeedbackRecord(ctx, t, db, models.TaxonomyScope{
		TenantID: tenantID, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	foreignRecord := insertScopeFeedbackRecord(ctx, t, db, models.TaxonomyScope{
		TenantID: otherTenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("Login was confusing")))
	query := `INSERT INTO taxonomy_topic_assignments
  (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,
   matched_tree_revision,graph_id,context_revision,provider,model)
  VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8,$9,$10,$11,$12)`

	for _, entry := range []struct {
		name  string
		index int
		value any
		code  string
	}{
		{"foreign tenant", 1, otherTenant, "23503"},
		{"foreign source", 2, foreignRecord, "23503"},
		{"foreign run topic", 3, otherTree.topicID, "23503"},
		{"fake legacy evidence", 6, `[{"start":0,"end":5}]`, "23514"},
		{"fake legacy context", 8, "pretend-context", "23514"},
		{"invalid source hash", 5, "incorrect", "23514"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			args := []any{live.runID, tenantID, ownRecord, live.topicID, "legacy", hash, "[]", nil, nil, nil, nil, nil}
			args[entry.index] = entry.value
			_, err := db.Exec(ctx, query, args...)

			var pgError *pgconn.PgError
			require.ErrorAs(t, err, &pgError)
			require.Equal(t, entry.code, pgError.Code)
		})
	}

	for _, index := range []int{7, 8, 9, 10, 11} {
		t.Run(fmt.Sprintf("verified missing field %d", index), func(t *testing.T) {
			args := []any{
				live.runID, tenantID, ownRecord, live.topicID, "verified", hash,
				`[{"start":0,"end":5}]`, int64(1), "applied-graph", int64(0), "synthetic-provider", "synthetic-model",
			}
			args[index] = nil
			_, err := db.Exec(ctx, query, args...)

			var pgError *pgconn.PgError
			require.ErrorAs(t, err, &pgError)
			require.Equal(t, "23514", pgError.Code)
			require.Equal(t, "taxonomy_topic_assignments_provenance_fields", pgError.ConstraintName)
		})
	}

	_, err := db.Exec(ctx, query, live.runID, tenantID, ownRecord, live.topicID, "legacy", hash, "[]", nil, nil, nil, nil, nil)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO taxonomy_record_selections (run_id,tenant_id,feedback_record_id,topic_id)
  VALUES($1,$2,$3,$4)`, live.runID, tenantID, ownRecord, live.topicID)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO taxonomy_record_processing (run_id,tenant_id,feedback_record_id,source_hash,state)
  VALUES($1,$2,$3,$4,'completed')`, live.runID, tenantID, ownRecord, hash)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `DELETE FROM feedback_records WHERE id=$1 AND tenant_id=$2`, ownRecord, tenantID)
	require.NoError(t, err)

	var derived int
	require.NoError(t, db.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM taxonomy_topic_assignments WHERE feedback_record_id=$1)
  +(SELECT count(*) FROM taxonomy_record_selections WHERE feedback_record_id=$1)
  +(SELECT count(*) FROM taxonomy_record_processing WHERE feedback_record_id=$1)`, ownRecord).Scan(&derived))
	require.Zero(t, derived, "source erasure physically cascades into every new derived table")
}
