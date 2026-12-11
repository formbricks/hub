package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// freezeTaxonomyDiscoverySample mixes recency, completed-unmatched answers and rotating history.
// Source rows already hold the admission transaction's shared locks; membership cannot widen later.
func freezeTaxonomyDiscoverySample(ctx context.Context, transaction tenantWriteTx, tenantID string,
	jobID, runID uuid.UUID, originalCount int64,
) error {
	if originalCount < models.TaxonomyDiscoveryMinimumSupport {
		return nil
	}

	var count int64

	err := transaction.QueryRow(ctx, `WITH frozen AS MATERIALIZED (
 SELECT input.feedback_record_id,fr.created_at,
 (processing.state='completed' AND processing.source_hash=input.source_hash
 AND NOT EXISTS(SELECT 1 FROM taxonomy_visible_assignments assignment
 WHERE assignment.tenant_id=$2 AND assignment.run_id=$3 AND assignment.feedback_record_id=fr.id)) AS unmatched
 FROM taxonomy_classification_inputs input JOIN feedback_records fr
 ON fr.id=input.feedback_record_id AND fr.tenant_id=input.tenant_id
 LEFT JOIN taxonomy_record_processing processing
 ON processing.tenant_id=$2 AND processing.run_id=$3 AND processing.feedback_record_id=fr.id
 WHERE input.job_id=$1 AND input.tenant_id=$2
 ), recent AS (
 SELECT feedback_record_id,row_number() OVER(ORDER BY created_at DESC,feedback_record_id)*3-2 AS priority
 FROM frozen ORDER BY created_at DESC,feedback_record_id LIMIT $4
 ), unmatched AS (
 SELECT feedback_record_id,row_number() OVER(ORDER BY created_at DESC,feedback_record_id)*3-1 AS priority
 FROM frozen WHERE unmatched ORDER BY created_at DESC,feedback_record_id LIMIT $4
 ), diverse AS (
 SELECT feedback_record_id,row_number() OVER(ORDER BY md5(feedback_record_id::text||$1::text),feedback_record_id)*3 AS priority
 FROM frozen ORDER BY md5(feedback_record_id::text||$1::text),feedback_record_id LIMIT $4
 ), mixed AS (
 SELECT feedback_record_id,min(priority) AS priority FROM (
 SELECT feedback_record_id,priority FROM recent UNION ALL
 SELECT feedback_record_id,priority FROM unmatched UNION ALL SELECT feedback_record_id,priority FROM diverse
 ) ranked GROUP BY feedback_record_id
 ), selected AS (
 SELECT feedback_record_id,row_number() OVER(ORDER BY priority,feedback_record_id)::integer AS position
 FROM mixed ORDER BY priority,feedback_record_id LIMIT $4
 ), inserted AS (
 INSERT INTO taxonomy_discovery_inputs(job_id,tenant_id,feedback_record_id,position)
 SELECT $1,$2,feedback_record_id,position FROM selected RETURNING feedback_record_id
 ) SELECT count(*) FROM inserted`, jobID, tenantID, runID, MaxTaxonomyRunInputRows).Scan(&count)
	if err != nil {
		return fmt.Errorf("freeze bounded taxonomy discovery membership: %w", err)
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET phase='discovery',discovery_record_count=$3 WHERE id=$1 AND tenant_id=$2`, jobID, tenantID, count); err != nil {
		return fmt.Errorf("save taxonomy discovery coverage: %w", err)
	}

	return nil
}
