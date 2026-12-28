package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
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

	// Proposals that a curation edit made unplaceable are dropped with their children: the
	// curator's tree wins. Records matched only to them stay pending for the next classification.
	additions, live, staged, err := readDiscoveredTopicPublication(ctx, transaction, job, run)
	if err != nil {
		return false, err
	}

	// Private trees are never curated mid-run, so a proposal they cannot place is a changed source.
	if !isLiveTreeTaxonomyJob(job.Kind) && len(additions) != staged {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
	}

	if len(additions) == 0 {
		return true, nil
	}

	// A curator may have grown the tree after the last batch checked capacity; the published tree
	// must stay processable by every later job. On the live tree the curator's tree wins: the
	// proposals are dropped and their records stay pending, while every other result still
	// publishes. A private tree is never curated, so there the job cannot complete.
	within, err := discoveredTopicsFitCapacity(ctx, transaction, run, live, publicationTopics(job, additions))
	if err != nil {
		return false, err
	}

	if !within {
		if !isLiveTreeTaxonomyJob(job.Kind) {
			return false, setClassificationJobTerminal(ctx, transaction, job, "unsupported", "processing_limit")
		}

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
) (additions []discoveredTopicPublication, live, staged int, err error) {
	vocabulary := &models.TaxonomyClassifyRequest{}
	if err := readClassificationTopics(ctx, transaction, run.ID, job.TreeID, vocabulary); err != nil {
		return nil, 0, 0, err
	}

	placed, staged, err := readPlaceableDiscoveryCandidates(ctx, transaction, job, run, vocabulary.Topics)
	if err != nil || len(placed) == 0 {
		return nil, len(vocabulary.Topics), staged, err
	}

	tokens := make([]uuid.UUID, 0, len(placed))
	for _, candidate := range placed {
		tokens = append(tokens, candidate.batchToken)
	}

	provenance, err := readDiscoveryBatchProvenance(ctx, transaction, job, tokens)
	if err != nil {
		return nil, 0, 0, err
	}

	result := make([]discoveredTopicPublication, 0, len(placed))

	for _, candidate := range placed {
		batch, ok := provenance[candidate.batchToken]
		if !ok {
			return nil, 0, 0, fmt.Errorf("%w: batch %s", errDiscoveryProvenanceMissing, candidate.batchToken)
		}

		parentID := job.TreeID
		if candidate.parentID != nil {
			parentID = *candidate.parentID
		}

		result = append(result, discoveredTopicPublication{
			id: candidate.id, parentID: parentID, label: candidate.label, level: candidate.level,
			provider: batch.provider, model: batch.model,
		})
	}

	return result, len(vocabulary.Topics), staged, nil
}

func publicationTopics(job *models.TaxonomyJob, additions []discoveredTopicPublication) []models.TaxonomyClassifyTopic {
	topics := make([]models.TaxonomyClassifyTopic, 0, len(additions))
	for _, addition := range additions {
		topic := models.TaxonomyClassifyTopic{ID: addition.id, Label: addition.label, Aliases: []string{}}
		if addition.parentID != job.TreeID {
			topic.ParentID = &addition.parentID
		}

		topics = append(topics, topic)
	}

	return topics
}

// discoveredTopicsFitCapacity applies the curated tree's topic count and encoded vocabulary limits
// to the live tree's live topics plus the additions, as an edit adding them would be checked.
func discoveredTopicsFitCapacity(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun,
	live int, additions []models.TaxonomyClassifyTopic,
) (bool, error) {
	if live+len(additions) > models.MaxCuratedTaxonomyTopics {
		return false, nil
	}

	err := requireCuratedVocabularyCapacity(ctx, transaction, run, additions...)

	if _, ok := errors.AsType[*huberrors.ValidationError](err); ok {
		return false, nil
	}

	return err == nil, err
}

// errDiscoveryProvenanceMissing means a staged proposal names a batch with no recorded compute
// provenance. Staging and provenance commit together, so this is an invariant violation.
var errDiscoveryProvenanceMissing = errors.New("proposed topic has no recorded discovery batch provenance")

type discoveryBatchProvenance struct {
	provider string
	model    string
}

// readDiscoveryBatchProvenance reads the compute provenance of the batches that staged the given
// proposals; batches that staged nothing are not read.
func readDiscoveryBatchProvenance(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, tokens []uuid.UUID,
) (map[uuid.UUID]discoveryBatchProvenance, error) {
	rows, err := transaction.Query(ctx, `SELECT token,provider,model FROM taxonomy_discovery_batches
 WHERE job_id=$1 AND tenant_id=$2 AND token=ANY($3::uuid[])`, job.ID, job.TenantID, tokens)
	if err != nil {
		return nil, fmt.Errorf("read discovery batch provenance: %w", err)
	}
	defer rows.Close()

	result := make(map[uuid.UUID]discoveryBatchProvenance)

	for rows.Next() {
		var (
			token uuid.UUID
			batch discoveryBatchProvenance
		)
		if err := rows.Scan(&token, &batch.provider, &batch.model); err != nil {
			return nil, fmt.Errorf("scan discovery batch provenance: %w", err)
		}

		result[token] = batch
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate discovery batch provenance: %w", err)
	}

	return result, nil
}
