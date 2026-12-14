package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// One statement observes staged labels and their hash together, including source-erasure markers.
func readTaxonomyJobVocabulary(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) (*models.TaxonomyClassifyRequest, string, error) {
	request := &models.TaxonomyClassifyRequest{
		TenantID: job.TenantID, JobID: job.ID.String(), TreeID: job.TreeID, TreeRevision: job.TreeRevision,
		Context: models.TaxonomyClassifyContext{GraphID: job.Context.GraphID, Revision: job.Context.Revision},
		Topics:  []models.TaxonomyClassifyTopic{}, Records: []models.TaxonomyClassifyRecord{},
	}
	if job.Context.Revision > 0 {
		var raw []byte
		if err := transaction.QueryRow(ctx, `SELECT context_document FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID).Scan(&raw); err != nil {
			return nil, "", fmt.Errorf("read frozen taxonomy context: %w", err)
		}

		var document models.KnowledgeGraphContextDocument
		if err := json.Unmarshal(raw, &document); err != nil {
			return nil, "", fmt.Errorf("decode frozen taxonomy context: %w", err)
		}

		canonical, _, err := document.CanonicalContent()
		if err != nil {
			return nil, "", errStoredTaxonomyContextInvalid
		}

		request.Context.Document = string(canonical)
	}

	if err := readClassificationTopics(ctx, transaction, run.ID, job.TreeID, request); err != nil {
		return nil, "", err
	}

	var (
		raw       []byte
		hash      string
		discarded bool
		expected  *string
	)

	err := transaction.QueryRow(ctx, `WITH candidates AS MATERIALIZED (
 SELECT candidate.id,parent_id,label,discarded,
 EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$4 AND node.id=candidate.id) AS published
 FROM taxonomy_discovery_candidates candidate
 WHERE job_id=$1 AND tenant_id=$2 ORDER BY candidate.id LIMIT $3
 ) SELECT COALESCE(jsonb_agg(jsonb_build_object('id',id,'parent_id',parent_id,'label',label,'aliases','[]'::jsonb)
 ORDER BY id) FILTER(WHERE NOT published),'[]'::jsonb),COALESCE(bool_or(discarded),FALSE),taxonomy_discovery_tree_hash($1),
 (SELECT discovery_tree_hash FROM taxonomy_classification_jobs WHERE id=$1 AND tenant_id=$2)
 FROM candidates`, job.ID, job.TenantID, models.MaxCuratedTaxonomyTopics+1, run.ID).Scan(&raw, &discarded, &hash, &expected)
	if err != nil {
		return nil, "", fmt.Errorf("read staged taxonomy vocabulary: %w", err)
	}

	if discarded || (expected != nil && *expected != hash) {
		return nil, "", setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
	}

	var additions []models.TaxonomyClassifyTopic
	if err := json.Unmarshal(raw, &additions); err != nil {
		return nil, "", fmt.Errorf("decode staged taxonomy vocabulary: %w", err)
	}

	if len(request.Topics)+len(additions) > models.MaxCuratedTaxonomyTopics {
		return nil, "", setClassificationJobTerminal(ctx, transaction, job, "unsupported", "processing_limit")
	}

	if len(additions) > 0 {
		request.TreeRevision++
		request.Topics = append(request.Topics, additions...)
	}

	return request, hash, nil
}

func readDiscoveryExclusions(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) ([]string, error) {
	rows, err := transaction.Query(ctx, `SELECT DISTINCT label FROM taxonomy_topic_exclusions
 WHERE tenant_id=$1 AND run_id=$2 ORDER BY label LIMIT $3`, job.TenantID, run.ID, models.TaxonomyDiscoveryExclusionLimit+1)
	if err != nil {
		return nil, fmt.Errorf("read discovery meaning exclusions: %w", err)
	}
	defer rows.Close()

	result := make([]string, 0)

	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("scan discovery meaning exclusion: %w", err)
		}

		result = append(result, label)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate discovery meaning exclusions: %w", err)
	}

	return result, nil
}
