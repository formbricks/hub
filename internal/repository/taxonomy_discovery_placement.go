package repository

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// stagedDiscoveryCandidate is an unpublished, undiscarded proposal of one job.
type stagedDiscoveryCandidate struct {
	id         uuid.UUID
	parentID   *uuid.UUID // nil: a top-level proposal under the job's root.
	label      string
	batchToken uuid.UUID
}

// placedDiscoveryCandidate is a proposal that can still join the live tree at level.
type placedDiscoveryCandidate struct {
	stagedDiscoveryCandidate

	level int
}

// placeDiscoveryCandidates applies "the curator's tree wins" to proposals staged before a curation
// edit. A proposal is dropped, with its whole subtree, when its meaning now matches a live label,
// alias or exclusion, when its parent topic was removed or merged away, or when a move pushed it
// past the level limit. live is the curated vocabulary (parent nil for children of the root).
// The result lists parents before children, ordered by level and then id.
func placeDiscoveryCandidates(live []models.TaxonomyClassifyTopic, exclusions []string,
	candidates []stagedDiscoveryCandidate,
) []placedDiscoveryCandidate {
	blocked := make(map[string]struct{}, len(live)+len(exclusions))
	parents := make(map[uuid.UUID]*uuid.UUID, len(live))

	for _, topic := range live {
		parents[topic.ID] = topic.ParentID

		blocked[models.TaxonomyMeaningKey(topic.Label)] = struct{}{}
		for _, alias := range topic.Aliases {
			blocked[models.TaxonomyMeaningKey(alias)] = struct{}{}
		}
	}

	for _, exclusion := range exclusions {
		blocked[models.TaxonomyMeaningKey(exclusion)] = struct{}{}
	}

	levels := liveTopicLevels(parents)
	children := make(map[uuid.UUID][]stagedDiscoveryCandidate, len(candidates))
	queue := make([]placedDiscoveryCandidate, 0, len(candidates))

	for _, candidate := range candidates {
		if candidate.parentID == nil {
			queue = append(queue, placedDiscoveryCandidate{candidate, 1})

			continue
		}

		if level, live := levels[*candidate.parentID]; live {
			queue = append(queue, placedDiscoveryCandidate{candidate, level + 1})

			continue
		}

		// The parent is another proposal, or a topic that is no longer live. Only a placed
		// proposal enqueues its children, so an orphan is never reached.
		children[*candidate.parentID] = append(children[*candidate.parentID], candidate)
	}

	placed := make([]placedDiscoveryCandidate, 0, len(candidates))

	for len(queue) > 0 {
		candidate := queue[0]
		queue = queue[1:]

		key := models.TaxonomyMeaningKey(candidate.label)
		if _, clash := blocked[key]; clash || candidate.level > models.MaxCuratedTaxonomyLevels {
			continue // Dropping a proposal never visits its children, so the subtree goes with it.
		}

		placed = append(placed, candidate)
		blocked[key] = struct{}{} // Two proposals with one meaning never both publish.

		for _, child := range children[candidate.id] {
			queue = append(queue, placedDiscoveryCandidate{child, candidate.level + 1})
		}
	}

	slices.SortFunc(placed, func(a, b placedDiscoveryCandidate) int {
		return cmp.Or(cmp.Compare(a.level, b.level), slices.Compare(a.id[:], b.id[:]))
	})

	return placed
}

// liveTopicLevels maps each live topic reachable from the root to its level (1 = under the root).
func liveTopicLevels(parents map[uuid.UUID]*uuid.UUID) map[uuid.UUID]int {
	levels := make(map[uuid.UUID]int, len(parents))

	for id := range parents {
		path := make([]uuid.UUID, 0, models.MaxCuratedTaxonomyLevels)
		level, current := 0, id

		for len(path) <= len(parents) {
			if known, ok := levels[current]; ok {
				level = known

				break
			}

			path = append(path, current)

			parent, ok := parents[current]
			if !ok {
				path = nil // A dangling parent: nothing on this path is reachable.

				break
			}

			if parent == nil {
				break
			}

			current = *parent
		}

		if len(path) > len(parents) {
			path = nil // A cycle, which move rejects: no node on it has a level.
		}

		for _, node := range slices.Backward(path) {
			level++
			levels[node] = level
		}
	}

	return levels
}

// readStagedDiscoveryCandidates lists a job's unpublished, undiscarded proposals.
func readStagedDiscoveryCandidates(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) ([]stagedDiscoveryCandidate, error) {
	rows, err := transaction.Query(ctx, `SELECT candidate.id,candidate.parent_id,candidate.label,candidate.batch_token
 FROM taxonomy_discovery_candidates candidate WHERE candidate.job_id=$1 AND candidate.tenant_id=$2 AND NOT candidate.discarded
 AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$3 AND node.id=candidate.id)
 ORDER BY candidate.id LIMIT $4`, job.ID, job.TenantID, run.ID, models.MaxCuratedTaxonomyTopics+1)
	if err != nil {
		return nil, fmt.Errorf("read staged discovery proposals: %w", err)
	}
	defer rows.Close()

	result := make([]stagedDiscoveryCandidate, 0)

	for rows.Next() {
		var candidate stagedDiscoveryCandidate
		if err := rows.Scan(&candidate.id, &candidate.parentID, &candidate.label, &candidate.batchToken); err != nil {
			return nil, fmt.Errorf("scan staged discovery proposal: %w", err)
		}

		result = append(result, candidate)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate staged discovery proposals: %w", err)
	}

	return result, nil
}

// errTaxonomyExclusionsOverLimit means a run holds more excluded meanings than removal admits.
// Removal enforces the limit on write, so this is an invariant violation, as in discovery requests.
var errTaxonomyExclusionsOverLimit = errors.New("excluded topic meanings exceed the discovery exclusion limit")

// placeableDiscovery is the result of placing a job's staged proposals on the curated tree.
type placeableDiscovery struct {
	placed     []placedDiscoveryCandidate
	staged     int
	exclusions []string // Read only when proposals are staged.
}

// readPlaceableDiscoveryCandidates returns the job's proposals that can still join the curated tree,
// how many were staged, and the exclusions it placed them against. live must already hold the
// curated vocabulary read in this transaction.
func readPlaceableDiscoveryCandidates(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun, live []models.TaxonomyClassifyTopic,
) (placeableDiscovery, error) {
	staged, err := readStagedDiscoveryCandidates(ctx, transaction, job, run)
	if err != nil || len(staged) == 0 {
		return placeableDiscovery{}, err
	}

	exclusions, err := readDiscoveryExclusions(ctx, transaction, job, run)
	if err != nil {
		return placeableDiscovery{}, err
	}

	if len(exclusions) > models.TaxonomyDiscoveryExclusionLimit {
		return placeableDiscovery{}, errTaxonomyExclusionsOverLimit
	}

	return placeableDiscovery{
		placed: placeDiscoveryCandidates(live, exclusions, staged), staged: len(staged), exclusions: exclusions,
	}, nil
}
