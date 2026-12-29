package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// readTaxonomyJobVocabulary reads the curated vocabulary and the job's placeable proposals. The
// proposal hash is read in a separate statement: an erasure committing between the two is caught
// by the next snapshot check.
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
		hash      string
		discarded bool
		expected  *string
	)

	err := transaction.QueryRow(ctx, `SELECT COALESCE((SELECT bool_or(discarded) FROM taxonomy_discovery_candidates
 WHERE job_id=$1 AND tenant_id=$2),FALSE),taxonomy_discovery_tree_hash($1),
 (SELECT discovery_tree_hash FROM taxonomy_classification_jobs WHERE id=$1 AND tenant_id=$2)`,
		job.ID, job.TenantID).Scan(&discarded, &hash, &expected)
	if err != nil {
		return nil, "", fmt.Errorf("read staged taxonomy vocabulary: %w", err)
	}

	if discarded || (expected != nil && *expected != hash) {
		return nil, "", setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
	}

	// Proposals staged before a curation edit are offered only while they can still join the
	// curated tree; publication applies the same rule, so compute never sees an orphaned parent.
	placeable, err := readPlaceableDiscoveryCandidates(ctx, transaction, job, run, request.Topics)
	if err != nil {
		return nil, "", err
	}

	additions := make([]models.TaxonomyClassifyTopic, 0, len(placeable.placed))
	for _, candidate := range placeable.placed {
		additions = append(additions, models.TaxonomyClassifyTopic{
			ID: candidate.id, ParentID: candidate.parentID, Label: candidate.label, Aliases: []string{},
		})
	}

	within := true
	if len(additions) > 0 { // The curated tree alone is bounded by curation, as before proposals.
		within, err = curatedVocabularyFits(request.Topics, placeable.exclusions, additions)
		if err != nil {
			return nil, "", err
		}
	}

	if !within {
		if !isLiveTreeTaxonomyJob(job.Kind) {
			return nil, "", setClassificationJobTerminal(ctx, transaction, job, "unsupported", "processing_limit")
		}

		// A curated add may have filled the tree since the proposals were staged. The curator's
		// tree wins: this batch is offered only the live vocabulary, and publication drops the
		// proposals unless the tree has room for them again by then.
		additions = nil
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
