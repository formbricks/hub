package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// Sources have already been locked and checked. Erased originals may be absent, but a returned
// claim must still match the original dispatched roster and hash before it can be retained.
func reconcileDiscoverySupport(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	request models.TaxonomyDiscoverRequest, candidates []models.TaxonomyDiscoveryCandidate,
) ([]models.TaxonomyDiscoveryCandidate, error) {
	if len(candidates) == 0 {
		return candidates, nil
	}

	dispatched := make(map[uuid.UUID]string, len(request.Records))

	ids := make([]uuid.UUID, 0, len(request.Records))
	for _, record := range request.Records {
		dispatched[record.ID] = record.SourceHash
		ids = append(ids, record.ID)
	}

	rows, err := transaction.Query(ctx, `SELECT feedback_record_id,source_hash FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3::uuid[])`, job.TenantID, job.ID, ids)
	if err != nil {
		return nil, fmt.Errorf("read surviving discovery support: %w", err)
	}
	defer rows.Close()

	surviving := make(map[uuid.UUID]string, len(ids))

	for rows.Next() {
		var (
			id   uuid.UUID
			hash string
		)
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, fmt.Errorf("scan surviving discovery support: %w", err)
		}

		surviving[id] = hash
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate surviving discovery support: %w", err)
	}

	result := make([]models.TaxonomyDiscoveryCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		support := make([]models.TaxonomyDiscoverySupport, 0, len(candidate.Support))

		seen := make(map[uuid.UUID]bool, len(candidate.Support))
		for _, claim := range candidate.Support {
			hash, dispatchedOriginal := dispatched[claim.RecordID]
			if !dispatchedOriginal || hash != claim.SourceHash || seen[claim.RecordID] {
				return nil, huberrors.NewConflictError("discovery support no longer matches the dispatched originals")
			}

			seen[claim.RecordID] = true
			if currentHash, exists := surviving[claim.RecordID]; exists {
				if currentHash != hash {
					return nil, huberrors.NewConflictError("discovery support no longer matches the dispatched originals")
				}

				support = append(support, claim)
			}
		}

		if len(support) >= models.TaxonomyDiscoveryMinimumSupport {
			candidate.Support = support
			result = append(result, candidate)
		}
	}

	return retainSupportedDiscoveryHierarchy(request.Topics, result), nil
}

// Withholding an unsupported parent must also withhold its proposed descendants.
func retainSupportedDiscoveryHierarchy(topics []models.TaxonomyClassifyTopic,
	candidates []models.TaxonomyDiscoveryCandidate,
) []models.TaxonomyDiscoveryCandidate {
	present := make(map[uuid.UUID]bool, len(topics)+len(candidates))
	for _, topic := range topics {
		present[topic.ID] = true
	}

	for _, candidate := range candidates {
		present[candidate.ID] = true
	}

	for changed := true; changed; {
		changed = false

		for _, candidate := range candidates {
			if present[candidate.ID] && candidate.ParentID != nil && !present[*candidate.ParentID] {
				delete(present, candidate.ID)

				changed = true
			}
		}
	}

	result := make([]models.TaxonomyDiscoveryCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if present[candidate.ID] {
			result = append(result, candidate)
		}
	}

	return result
}
