package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

func publishClassificationAssignments(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) error {
	// Capture the established compatibility choice before adding any new direct links.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_selections(run_id,tenant_id,feedback_record_id,topic_id)
 SELECT run_id,tenant_id,feedback_record_id,leaf_node_id FROM taxonomy_current_record_topics
 WHERE run_id=$1 AND tenant_id=$2 ON CONFLICT DO NOTHING`, run.ID, job.TenantID); err != nil {
		return fmt.Errorf("retain compatibility topic selections: %w", err)
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,matched_tree_revision,
 graph_id,context_revision,provider,model)
 SELECT $3::uuid,input.tenant_id,input.feedback_record_id,(assignment->>'topic_id')::uuid,'verified',input.source_hash,
 assignment->'evidence',$4::bigint,$5::varchar(255),$6::bigint,input.result->>'provider',input.result->>'model'
 FROM taxonomy_classification_inputs input CROSS JOIN LATERAL jsonb_array_elements(input.result->'assignments') assignment
 JOIN taxonomy_nodes node ON node.id=(assignment->>'topic_id')::uuid AND node.run_id=$3 AND node.removed_at IS NULL
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='completed' ON CONFLICT DO NOTHING`,
		job.TenantID, job.ID, run.ID, run.CurationRevision, job.Context.GraphID, job.Context.Revision); err != nil {
		return fmt.Errorf("publish verified taxonomy assignments: %w", err)
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state,reason)
 SELECT $3::uuid,tenant_id,feedback_record_id,source_hash,'completed',NULL FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND state='completed'
 ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET source_hash=EXCLUDED.source_hash,state='completed',reason=NULL,updated_at=NOW()`,
		job.TenantID, job.ID, run.ID); err != nil {
		return fmt.Errorf("publish completed classification state: %w", err)
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_selections(run_id,tenant_id,feedback_record_id,topic_id)
 SELECT run_id,tenant_id,feedback_record_id,topic_id FROM (
 SELECT DISTINCT ON(feedback_record_id) run_id,tenant_id,feedback_record_id,topic_id
 FROM taxonomy_visible_assignments WHERE run_id=$1 AND tenant_id=$2 ORDER BY feedback_record_id,topic_id
 ) chosen ON CONFLICT DO NOTHING`, run.ID, job.TenantID); err != nil {
		return fmt.Errorf("choose stable compatibility topics: %w", err)
	}

	// Private draft work must not acknowledge originals that still belong to the live tree.
	if job.Kind == "draft" {
		return nil
	}

	// Source rows are already locked. A later source version must survive publication,
	// even when a Refresh and incoming manifest happened to cover the same answer.
	if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_changes change
 WHERE change.tenant_id=$1 AND (change.claimed_job_id=$2 OR EXISTS(
 SELECT 1 FROM taxonomy_classification_inputs input WHERE input.tenant_id=$1 AND input.job_id=$2
 AND input.feedback_record_id=change.feedback_record_id AND input.change_version=change.version))`, job.TenantID, job.ID); err != nil {
		return fmt.Errorf("acknowledge classified source versions: %w", err)
	}

	return nil
}
