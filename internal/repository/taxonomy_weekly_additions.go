package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// GetWeeklyAdditions reads one statement snapshot of the latest completed weekly job on the live tree.
// The request tenant scopes both the job and published nodes; cursor identities never authorize access.
func (r *TaxonomyJobsRepository) GetWeeklyAdditions(ctx context.Context,
	query models.TaxonomyWeeklyAdditionsQuery,
) (*models.TaxonomyWeeklyAdditions, error) {
	if query.TenantID == "" || query.Limit < 1 || query.Limit > 100 {
		return nil, huberrors.NewValidationError("weekly_additions", "a tenant and a page size from 1 to 100 are required")
	}

	var after *uuid.UUID
	if query.After != uuid.Nil {
		after = &query.After
	}

	rows, err := r.db.Query(ctx, `WITH latest AS (
 SELECT job.id,job.tree_id,job.run_id,job.updated_at FROM taxonomy_classification_jobs job
 JOIN taxonomy_active_runs active ON active.tenant_id=$1 AND active.run_id=job.run_id
 AND active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id=''
 WHERE job.tenant_id=$1 AND job.kind='weekly' AND job.state='completed'
 ORDER BY job.updated_at DESC,job.id DESC LIMIT 1
 ) SELECT latest.id,latest.tree_id,latest.updated_at,topic.id,topic.label FROM latest
 LEFT JOIN LATERAL (
 SELECT node.id,node.label FROM taxonomy_discovery_candidates candidate
 JOIN taxonomy_nodes node ON node.id=candidate.id AND node.run_id=latest.run_id AND node.removed_at IS NULL
 WHERE candidate.tenant_id=$1 AND candidate.job_id=latest.id AND NOT candidate.discarded
 AND ($2::uuid IS NULL OR node.id>$2) ORDER BY node.id LIMIT $3
 ) topic ON TRUE ORDER BY topic.id`, query.TenantID, after, query.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("read published weekly additions: %w", err)
	}
	defer rows.Close()

	result := &models.TaxonomyWeeklyAdditions{Topics: []models.TaxonomyAddedTopic{}}

	for rows.Next() {
		var (
			id    *uuid.UUID
			label *string
		)
		if err := rows.Scan(&result.JobID, &result.TreeID, &result.CompletedAt, &id, &label); err != nil {
			return nil, fmt.Errorf("scan published weekly addition: %w", err)
		}

		if id != nil && label != nil {
			result.Topics = append(result.Topics, models.TaxonomyAddedTopic{ID: *id, Label: *label})
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate published weekly additions: %w", err)
	}

	if query.JobID != uuid.Nil && (result.JobID == nil || *result.JobID != query.JobID) {
		return nil, huberrors.NewConflictError("weekly publication changed; reload the notice")
	}

	if len(result.Topics) > query.Limit {
		last := result.Topics[query.Limit-1].ID
		result.NextAfter = &last
		result.Topics = result.Topics[:query.Limit]
	}

	return result, nil
}
