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

	// A match on a topic merged while the job ran publishes on the merge target. When a record
	// matched both, one row per target keeps the direct match's evidence. A live-tree batch
	// offered only the curated tree stamps the revision it was computed against, not the one the
	// job finished on, so a redirected match names the vocabulary that produced its evidence under
	// its target's ID. A batch that also carried proposals stamps the publication revision.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,matched_tree_revision,
 graph_id,context_revision,provider,model)
 SELECT DISTINCT ON(input.feedback_record_id,node.id)
 $3::uuid,input.tenant_id,input.feedback_record_id,node.id,'verified',input.source_hash,
 assignment->'evidence',COALESCE(input.matched_tree_revision,$4::bigint),$5::varchar(255),$6::bigint,
 input.result->>'provider',input.result->>'model'
 FROM taxonomy_classification_inputs input CROSS JOIN LATERAL jsonb_array_elements(input.result->'assignments') assignment
 LEFT JOIN taxonomy_topic_redirects redirect ON redirect.run_id=$3 AND redirect.source_topic_id=(assignment->>'topic_id')::uuid
 JOIN taxonomy_nodes node ON node.id=COALESCE(redirect.target_topic_id,(assignment->>'topic_id')::uuid)
 AND node.run_id=$3 AND node.removed_at IS NULL
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='completed'
 ORDER BY input.feedback_record_id,node.id,redirect.source_topic_id IS NOT NULL
 ON CONFLICT(run_id,feedback_record_id,topic_id) DO UPDATE SET
 provenance=EXCLUDED.provenance,source_hash=EXCLUDED.source_hash,evidence=EXCLUDED.evidence,
 matched_tree_revision=EXCLUDED.matched_tree_revision,graph_id=EXCLUDED.graph_id,
 context_revision=EXCLUDED.context_revision,provider=EXCLUDED.provider,model=EXCLUDED.model,created_at=EXCLUDED.created_at
 WHERE taxonomy_topic_assignments.source_hash<>EXCLUDED.source_hash`,
		job.TenantID, job.ID, run.ID, run.CurationRevision, job.Context.GraphID, job.Context.Revision); err != nil {
		return fmt.Errorf("publish verified taxonomy assignments: %w", err)
	}

	// A match whose topic was removed while the job ran (or a proposal dropped for the curator's
	// tree) needs another classification; it cannot become a successful result. Merged topics
	// resolve to their target above, so only matches with no live topic count here. A result
	// another job completed for the same answer after this job saved its input is newer: an older
	// job (a resumed Refresh, say) does not turn it back to pending. The row is stamped when it is
	// written, after the dataset lock, so it orders after any job that ended before this publication;
	// incoming admission compares that time with a failed incoming job's end.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state,reason,updated_at)
 SELECT $3::uuid,input.tenant_id,input.feedback_record_id,input.source_hash,
 CASE WHEN EXISTS(SELECT 1 FROM jsonb_array_elements(input.result->'assignments') assignment
 LEFT JOIN taxonomy_topic_redirects redirect ON redirect.run_id=$3 AND redirect.source_topic_id=(assignment->>'topic_id')::uuid
 WHERE NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$3
 AND node.id=COALESCE(redirect.target_topic_id,(assignment->>'topic_id')::uuid) AND node.removed_at IS NULL))
 THEN 'pending' ELSE 'completed' END,NULL,clock_timestamp()
 FROM taxonomy_classification_inputs input WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='completed'
 ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET source_hash=EXCLUDED.source_hash,state=EXCLUDED.state,
 reason=NULL,updated_at=EXCLUDED.updated_at
 WHERE NOT (taxonomy_record_processing.state='completed' AND EXCLUDED.state='pending'
 AND taxonomy_record_processing.source_hash=EXCLUDED.source_hash
 AND taxonomy_record_processing.updated_at>(SELECT input.updated_at FROM taxonomy_classification_inputs input
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.feedback_record_id=EXCLUDED.feedback_record_id))`,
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
	// even when a Refresh and incoming manifest happened to cover the same answer. A record left
	// pending because curation removed its match is not classified yet: it keeps its receipt too.
	if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_changes change
 WHERE change.tenant_id=$1 AND EXISTS(
 SELECT 1 FROM taxonomy_classification_inputs input JOIN taxonomy_record_processing processing
 ON processing.run_id=$3 AND processing.tenant_id=input.tenant_id
 AND processing.feedback_record_id=input.feedback_record_id AND processing.source_hash=input.source_hash
 AND processing.state='completed'
 WHERE input.tenant_id=$1 AND input.job_id=$2
 AND input.state='completed' AND input.feedback_record_id=change.feedback_record_id
 AND (change.claimed_job_id=$2 OR input.change_version=change.version))`, job.TenantID, job.ID, run.ID); err != nil {
		return fmt.Errorf("acknowledge classified source versions: %w", err)
	}

	// Hand a record this publication left pending back to incoming automation: release this job's
	// claim on its receipt, or restore one an overlapping job already acknowledged. A receipt another
	// job still claims stays with it. Source rows are already locked, preserving source -> receipt.
	if _, err := transaction.Exec(ctx, `WITH pending AS MATERIALIZED (
 SELECT DISTINCT input.feedback_record_id FROM taxonomy_classification_inputs input
 JOIN taxonomy_record_processing processing ON processing.run_id=$3 AND processing.tenant_id=input.tenant_id
 AND processing.feedback_record_id=input.feedback_record_id AND processing.source_hash=input.source_hash
 AND processing.state='pending'
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='completed'
 ORDER BY input.feedback_record_id
 ), versions AS (
 INSERT INTO taxonomy_classification_source_versions(tenant_id,feedback_record_id,version)
 SELECT $1,pending.feedback_record_id,COALESCE(change.version,nextval('taxonomy_classification_changes_version_seq'))
 FROM pending LEFT JOIN taxonomy_classification_changes change
 ON change.tenant_id=$1 AND change.feedback_record_id=pending.feedback_record_id
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET version=taxonomy_classification_source_versions.version
 RETURNING feedback_record_id,version
 ) INSERT INTO taxonomy_classification_changes(tenant_id,feedback_record_id,version)
 SELECT $1,feedback_record_id,version FROM versions
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET claimed_job_id=NULL,updated_at=clock_timestamp()
 WHERE taxonomy_classification_changes.claimed_job_id=$2`, job.TenantID, job.ID, run.ID); err != nil {
		return fmt.Errorf("hand curation-invalidated records back to incoming: %w", err)
	}

	return nil
}
