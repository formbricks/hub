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
 WHERE run_id=$1 AND tenant_id=$2 AND feedback_record_id IN (
 SELECT feedback_record_id FROM taxonomy_classification_inputs WHERE tenant_id=$2 AND job_id=$3
 ) ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET topic_id=EXCLUDED.topic_id
 WHERE taxonomy_record_selections.topic_id IS DISTINCT FROM EXCLUDED.topic_id`, run.ID, job.TenantID, job.ID); err != nil {
		return fmt.Errorf("retain compatibility topic selections: %w", err)
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,matched_tree_revision,
 graph_id,context_revision,provider,model)
 SELECT $3::uuid,input.tenant_id,input.feedback_record_id,(assignment->>'topic_id')::uuid,'verified',input.source_hash,
 assignment->'evidence',$4::bigint,$5::varchar(255),$6::bigint,input.result->>'provider',input.result->>'model'
 FROM taxonomy_classification_inputs input CROSS JOIN LATERAL jsonb_array_elements(input.result->'assignments') assignment
 JOIN taxonomy_nodes node ON node.id=(assignment->>'topic_id')::uuid AND node.run_id=$3 AND node.removed_at IS NULL
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='completed'
 ON CONFLICT(run_id,feedback_record_id,topic_id) DO UPDATE SET
 provenance=EXCLUDED.provenance,source_hash=EXCLUDED.source_hash,evidence=EXCLUDED.evidence,
 matched_tree_revision=EXCLUDED.matched_tree_revision,graph_id=EXCLUDED.graph_id,
 context_revision=EXCLUDED.context_revision,provider=EXCLUDED.provider,model=EXCLUDED.model,created_at=EXCLUDED.created_at
 WHERE taxonomy_topic_assignments.source_hash<>EXCLUDED.source_hash`,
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
 FROM taxonomy_visible_assignments WHERE run_id=$1 AND tenant_id=$2 AND feedback_record_id IN (
 SELECT feedback_record_id FROM taxonomy_classification_inputs WHERE tenant_id=$2 AND job_id=$3
 ) ORDER BY feedback_record_id,topic_id
 ) chosen ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET topic_id=EXCLUDED.topic_id
 WHERE NOT EXISTS(SELECT 1 FROM taxonomy_visible_assignments current
 WHERE current.run_id=taxonomy_record_selections.run_id AND current.tenant_id=taxonomy_record_selections.tenant_id
 AND current.feedback_record_id=taxonomy_record_selections.feedback_record_id
 AND current.topic_id=taxonomy_record_selections.topic_id)`, run.ID, job.TenantID, job.ID); err != nil {
		return fmt.Errorf("choose stable compatibility topics: %w", err)
	}

	// Private draft work must not acknowledge originals that still belong to the live tree.
	if job.Kind == "draft" {
		return nil
	}

	// A failed peer retains its receipt. Source rows are already locked; a later version must survive,
	// even when a Refresh and incoming manifest happened to cover the same answer.
	if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_changes change
 WHERE change.tenant_id=$1 AND EXISTS(
 SELECT 1 FROM taxonomy_classification_inputs input WHERE input.tenant_id=$1 AND input.job_id=$2
 AND input.state='completed' AND input.feedback_record_id=change.feedback_record_id
 AND (change.claimed_job_id=$2 OR input.change_version=change.version))`, job.TenantID, job.ID); err != nil {
		return fmt.Errorf("acknowledge classified source versions: %w", err)
	}

	return nil
}
