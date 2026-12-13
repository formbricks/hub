package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

type discoveredTopicPublication struct {
	id       uuid.UUID
	parentID uuid.UUID
	label    string
	level    int
	provider string
	model    string
}

// Source locks are held for the whole finite history before this final support/hash recheck.
func publishDiscoveryCandidates(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, run *models.TaxonomyRun,
) (bool, error) {
	current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
	if err != nil || !current {
		return current, err
	}

	var supported bool
	if err := transaction.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM taxonomy_discovery_candidates candidate
 WHERE candidate.job_id=$1 AND candidate.tenant_id=$2
 AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$4 AND node.id=candidate.id)
 AND (candidate.discarded OR (
 SELECT count(*) FROM taxonomy_discovery_support support JOIN taxonomy_classification_inputs input
 ON input.job_id=support.job_id AND input.tenant_id=support.tenant_id AND input.feedback_record_id=support.feedback_record_id
 AND input.source_hash=support.source_hash WHERE support.job_id=$1 AND support.tenant_id=$2
 AND support.candidate_id=candidate.id)<$3))`, job.ID, job.TenantID,
		models.TaxonomyDiscoveryMinimumSupport, run.ID).Scan(&supported); err != nil {
		return false, fmt.Errorf("recheck original discovery support: %w", err)
	}

	if !supported {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
	}

	additions, count, err := readDiscoveredTopicPublication(ctx, transaction, job, run)
	if err != nil {
		return false, err
	}

	if len(additions) != count {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
	}

	if len(additions) == 0 {
		return true, nil
	}

	for _, addition := range additions {
		if addition.level < 1 || addition.level > models.MaxCuratedTaxonomyLevels {
			return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
		}
	}

	var actorID string
	if err := transaction.QueryRow(ctx, `SELECT actor_id FROM taxonomy_classification_jobs WHERE id=$1 AND tenant_id=$2`,
		job.ID, job.TenantID).Scan(&actorID); err != nil {
		return false, fmt.Errorf("read discovery publication actor: %w", err)
	}

	for _, addition := range additions {
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_nodes SET node_type='branch',updated_at=NOW()
 WHERE run_id=$1
 AND id=$2
 AND node_type='leaf'`,
			run.ID, addition.parentID); err != nil {
			return false, fmt.Errorf("promote discovered topic destination: %w", err)
		}

		if err := ensureSiblingAppendCapacity(ctx, transaction, run.ID, addition.parentID, 1); err != nil {
			return false, err
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_nodes
 (id,run_id,parent_id,node_type,label,original_label,level,sort_order)
 SELECT $1::uuid,$2::uuid,$3::uuid,'branch',$4::text,$4::text,$5::integer,COALESCE(MAX(sort_order),-1)+1
 FROM taxonomy_nodes WHERE run_id=$2 AND parent_id=$3`, addition.id, run.ID, addition.parentID,
			addition.label, addition.level); err != nil {
			return false, fmt.Errorf("publish supported topic addition: %w", err)
		}

		if err := insertNodeEvent(ctx, transaction, run, addition.id, "add", actorID, nil,
			map[string]any{
				"label": addition.label, "parent_id": addition.parentID, "origin": "discovery",
				"job_id": job.ID, "provider": addition.provider, "model": addition.model,
			}); err != nil {
			return false, err
		}
	}

	revision, err := bumpCurationRevision(ctx, transaction, run)
	if err != nil {
		return false, err
	}

	run.CurationRevision = revision

	return true, nil
}

func readDiscoveredTopicPublication(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, run *models.TaxonomyRun,
) ([]discoveredTopicPublication, int, error) {
	var count int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM taxonomy_discovery_candidates candidate
 WHERE job_id=$1 AND tenant_id=$2
 AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$3 AND node.id=candidate.id)`,
		job.ID, job.TenantID, run.ID).Scan(&count); err != nil {
		return nil, 0, fmt.Errorf("count proposed topic additions: %w", err)
	}

	rows, err := transaction.Query(ctx, `WITH RECURSIVE additions AS (
 SELECT candidate.id,COALESCE(candidate.parent_id,$3) AS parent_id,candidate.label,parent.level+1 AS level,candidate.batch_token
 FROM taxonomy_discovery_candidates candidate JOIN taxonomy_nodes parent
 ON parent.id=COALESCE(candidate.parent_id,$3) AND parent.run_id=$4 AND parent.removed_at IS NULL
 WHERE candidate.job_id=$1 AND candidate.tenant_id=$2 AND NOT candidate.discarded
 AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$4 AND node.id=candidate.id)
 UNION ALL
 SELECT child.id,child.parent_id,child.label,parent.level+1,child.batch_token
 FROM taxonomy_discovery_candidates child JOIN additions parent ON child.parent_id=parent.id
 WHERE child.job_id=$1 AND child.tenant_id=$2 AND NOT child.discarded AND parent.level<$5
 AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$4 AND node.id=child.id)
 ) SELECT additions.id,additions.parent_id,additions.label,additions.level,batch.provider,batch.model
 FROM additions JOIN taxonomy_discovery_batches batch ON batch.job_id=$1 AND batch.tenant_id=$2
 AND batch.token=additions.batch_token ORDER BY additions.level,additions.id LIMIT $6`,
		job.ID, job.TenantID, job.TreeID, run.ID, models.MaxCuratedTaxonomyLevels, models.MaxCuratedTaxonomyTopics+1)
	if err != nil {
		return nil, 0, fmt.Errorf("read proposed topic hierarchy: %w", err)
	}
	defer rows.Close()

	result := make([]discoveredTopicPublication, 0, count)

	for rows.Next() {
		var addition discoveredTopicPublication
		if err := rows.Scan(&addition.id, &addition.parentID, &addition.label, &addition.level,
			&addition.provider, &addition.model); err != nil {
			return nil, 0, fmt.Errorf("scan proposed topic publication: %w", err)
		}

		result = append(result, addition)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate proposed topic publication: %w", err)
	}

	return result, count, nil
}
