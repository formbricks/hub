package repository

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// MergeTopic commits the assignment union, surviving children and identity redirects together.
func (r *TaxonomyRepository) MergeTopic(
	ctx context.Context, topicID uuid.UUID, req models.MergeTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	requestHash, err := curationRequestHash(struct {
		TopicID uuid.UUID                        `json:"topic_id"`
		Request models.MergeTaxonomyTopicRequest `json:"request"`
	}{topicID, req})
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyTopicMutationResponse

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		result, err = replayCurationMutation(ctx, transaction, run, req.MutationID, "merge", requestHash)
		if err == nil {
			return nil
		}

		if !errors.Is(err, errCurationMutationNotFound) {
			return err
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		source, err := curatedParent(ctx, transaction, run, topicID)
		if err != nil {
			return err
		}

		target, err := curatedParent(ctx, transaction, run, req.TargetID)
		if err != nil {
			return err
		}

		if source.NodeType == models.TaxonomyNodeTypeRoot || target.NodeType == models.TaxonomyNodeTypeRoot {
			return huberrors.NewValidationError("target_id", "the invisible tree root cannot be merged")
		}

		if err := requireMergeFits(ctx, transaction, run, source, target); err != nil {
			return err
		}

		aliases, err := mergedMatchingSynonyms(source, target)
		if err != nil {
			return err
		}

		target, err = queryTaxonomyNode(ctx, transaction, `WITH taxonomy_nodes AS (
   UPDATE taxonomy_nodes SET matching_synonyms=$3,updated_at=NOW() WHERE id=$1 AND run_id=$2 RETURNING *
  )`+taxonomyNodeSelect+` FROM taxonomy_nodes`, target.ID, run.ID, aliases)
		if err != nil {
			return fmt.Errorf("retain merged matching vocabulary: %w", err)
		}

		if err := mergeTopicAssignments(ctx, transaction, run, source.ID, target.ID); err != nil {
			return err
		}

		if err := mergeTopicChildren(ctx, transaction, run, source, target); err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_topic_redirects SET target_topic_id=$3
			WHERE run_id=$1 AND tenant_id=$4 AND target_topic_id=$2`, run.ID, source.ID, target.ID, run.TenantID); err != nil {
			return fmt.Errorf("collapse merged topic redirects: %w", err)
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_redirects(run_id,tenant_id,source_topic_id,target_topic_id)
			VALUES ($1,$2,$3,$4)`, run.ID, run.TenantID, source.ID, target.ID); err != nil {
			return fmt.Errorf("record merged topic redirect: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_nodes SET removed_at=NOW(),removed_by=$3,updated_at=NOW()
			WHERE id=$1 AND run_id=$2`, source.ID, run.ID, req.ActorID); err != nil {
			return fmt.Errorf("retire merged source topic: %w", err)
		}

		if err := requireCuratedVocabularyCapacity(ctx, transaction, run); err != nil {
			return err
		}

		revision, err := bumpCurationRevision(ctx, transaction, run)
		if err != nil {
			return err
		}

		if err := insertNodeEvent(ctx, transaction, run, source.ID, "merge", req.ActorID,
			map[string]any{"label": source.Label, "parent_id": source.ParentID}, map[string]any{"target_id": target.ID}); err != nil {
			return err
		}

		result = &models.TaxonomyTopicMutationResponse{Node: target, Revision: revision}

		return saveCurationMutation(ctx, transaction, run, req.MutationID, "merge", requestHash, result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func requireMergeFits(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, source, target *models.TaxonomyNode) error {
	var (
		cycle  bool
		height int
	)
	if err := transaction.QueryRow(ctx, `WITH RECURSIVE subtree AS (
		SELECT id,level FROM taxonomy_nodes WHERE id=$1 AND run_id=$2 AND removed_at IS NULL
		UNION ALL
		SELECT child.id,child.level FROM taxonomy_nodes child JOIN subtree parent ON child.parent_id=parent.id
		WHERE child.run_id=$2 AND child.removed_at IS NULL
	) SELECT bool_or(id=$3),max(level)-$4 FROM subtree`, source.ID, run.ID, target.ID, source.Level).Scan(&cycle, &height); err != nil {
		return fmt.Errorf("inspect merged topic subtree: %w", err)
	}

	if cycle {
		return huberrors.NewValidationError("target_id", "a topic cannot merge into its own subtree")
	}

	if target.Level+height > models.MaxCuratedTaxonomyLevels {
		return huberrors.NewValidationError("target_id", "the preserved children must fit within four visible levels")
	}

	rows, err := transaction.Query(ctx, `SELECT parent_id,label FROM taxonomy_nodes
  WHERE run_id=$1 AND parent_id IN($2,$3) AND id<>$2 AND removed_at IS NULL LIMIT $4`,
		run.ID, source.ID, target.ID, models.MaxCuratedTaxonomyTopics+1)
	if err != nil {
		return fmt.Errorf("read merged children: %w", err)
	}
	defer rows.Close()

	targetLabels := make(map[string]bool)

	var sourceLabels []string

	for rows.Next() {
		var (
			parentID uuid.UUID
			label    string
		)
		if err := rows.Scan(&parentID, &label); err != nil {
			return fmt.Errorf("scan merged child: %w", err)
		}

		if parentID == source.ID {
			sourceLabels = append(sourceLabels, label)
		} else {
			targetLabels[topicLabelKey(label)] = true
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate merged children: %w", err)
	}

	for _, label := range sourceLabels {
		key := topicLabelKey(label)
		if targetLabels[key] {
			return huberrors.NewConflictError("merged children have conflicting labels under the destination")
		}

		targetLabels[key] = true
	}

	return nil
}

func mergeTopicAssignments(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, sourceID, targetID uuid.UUID) error {
	// Freeze a previously selected source before its live path disappears. Keep unrelated choices.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_selections(run_id,tenant_id,feedback_record_id,topic_id)
		SELECT run_id,tenant_id,feedback_record_id,$4 FROM taxonomy_current_record_topics
		WHERE run_id=$1 AND tenant_id=$2 AND leaf_node_id=$3
		ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET topic_id=EXCLUDED.topic_id`, run.ID, run.TenantID, sourceID, targetID); err != nil {
		return fmt.Errorf("redirect compatibility selections: %w", err)
	}
	// Freeze a legacy survivor before inserting the source can suppress its fallback row.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,
 matched_tree_revision,graph_id,context_revision,provider,model,created_at)
 SELECT run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,
 matched_tree_revision,graph_id,context_revision,provider,model,created_at
 FROM taxonomy_visible_assignments WHERE run_id=$1 AND tenant_id=$2 AND topic_id=$3
 ON CONFLICT(run_id,feedback_record_id,topic_id) DO NOTHING`, run.ID, run.TenantID, targetID); err != nil {
		return fmt.Errorf("retain surviving merge provenance: %w", err)
	}
	// The effective view includes eligible legacy links. Their evidence stays empty; verified links
	// retain the original evidence and compute revisions. An existing survivor link wins the union.
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
		(run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash,evidence,
   matched_tree_revision,graph_id,context_revision,provider,model,created_at)
		SELECT run_id,tenant_id,feedback_record_id,$4,provenance,source_hash,evidence,
   matched_tree_revision,graph_id,context_revision,provider,model,created_at
		FROM taxonomy_visible_assignments WHERE run_id=$1 AND tenant_id=$2 AND topic_id=$3
		ON CONFLICT(run_id,feedback_record_id,topic_id) DO UPDATE SET
   provenance=EXCLUDED.provenance,source_hash=EXCLUDED.source_hash,evidence=EXCLUDED.evidence,
   matched_tree_revision=EXCLUDED.matched_tree_revision,graph_id=EXCLUDED.graph_id,
   context_revision=EXCLUDED.context_revision,provider=EXCLUDED.provider,model=EXCLUDED.model,created_at=EXCLUDED.created_at
  WHERE taxonomy_topic_assignments.source_hash<>EXCLUDED.source_hash`, run.ID, run.TenantID, sourceID, targetID); err != nil {
		return fmt.Errorf("union merged topic assignments: %w", err)
	}

	return invalidateUntransferredMergeProcessing(ctx, transaction, run, sourceID)
}

// A source hash hidden by an import correction cannot be copied from the visible view. Keep its
// receipt pending so restoring that input cannot masquerade as a successful no-match result.
func invalidateUntransferredMergeProcessing(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, sourceID uuid.UUID,
) error {
	_, err := transaction.Exec(ctx, `UPDATE taxonomy_record_processing processing
 SET state='pending',reason=NULL,updated_at=NOW()
 WHERE processing.run_id=$1 AND processing.tenant_id=$2 AND processing.state='completed'
 AND (EXISTS (
  SELECT 1 FROM taxonomy_topic_assignments assignment
  WHERE assignment.run_id=$1 AND assignment.tenant_id=$2 AND assignment.topic_id=$3
   AND assignment.feedback_record_id=processing.feedback_record_id AND assignment.source_hash=processing.source_hash
 ) OR EXISTS (
  SELECT 1 FROM taxonomy_cluster_memberships membership
  JOIN taxonomy_nodes node ON node.cluster_id=membership.cluster_id AND node.run_id=membership.run_id
  JOIN taxonomy_runs run ON run.id=membership.run_id AND run.tenant_id=membership.tenant_id
  WHERE membership.run_id=$1 AND membership.tenant_id=$2 AND node.id=$3 AND run.assignments_adopted_at IS NULL
   AND membership.feedback_record_id=processing.feedback_record_id
 )) AND NOT EXISTS (
  SELECT 1 FROM taxonomy_visible_assignments assignment
  WHERE assignment.run_id=$1 AND assignment.tenant_id=$2 AND assignment.topic_id=$3
   AND assignment.feedback_record_id=processing.feedback_record_id AND assignment.source_hash=processing.source_hash
 )`, run.ID, run.TenantID, sourceID)
	if err != nil {
		return fmt.Errorf("invalidate hidden merged source processing: %w", err)
	}

	return nil
}

func mergeTopicChildren(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, source, target *models.TaxonomyNode,
) error {
	var childCount int64
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM taxonomy_nodes
 WHERE run_id=$1 AND parent_id=$2 AND removed_at IS NULL`, run.ID, source.ID).Scan(&childCount); err != nil {
		return fmt.Errorf("count merged topic children: %w", err)
	}

	if err := ensureSiblingAppendCapacity(ctx, transaction, run.ID, target.ID, childCount); err != nil {
		return err
	}

	if _, err := transaction.Exec(ctx, `WITH RECURSIVE subtree AS (
		SELECT id FROM taxonomy_nodes WHERE run_id=$1 AND parent_id=$2 AND removed_at IS NULL
		UNION ALL
		SELECT child.id FROM taxonomy_nodes child JOIN subtree parent ON child.parent_id=parent.id
		WHERE child.run_id=$1 AND child.removed_at IS NULL
	) UPDATE taxonomy_nodes SET level=level+$3,updated_at=NOW() WHERE run_id=$1 AND id IN(SELECT id FROM subtree)`,
		run.ID, source.ID, target.Level-source.Level); err != nil {
		return fmt.Errorf("adjust merged child levels: %w", err)
	}

	if _, err := transaction.Exec(ctx, `WITH children AS (
		SELECT id,row_number() OVER(ORDER BY sort_order,id) AS position FROM taxonomy_nodes
		WHERE run_id=$1 AND parent_id=$2 AND removed_at IS NULL
	), last_child AS (
		SELECT COALESCE(max(sort_order),-1) AS position FROM taxonomy_nodes
		WHERE run_id=$1 AND parent_id=$3
	) UPDATE taxonomy_nodes node SET parent_id=$3,sort_order=last_child.position+children.position,updated_at=NOW()
	FROM children CROSS JOIN last_child WHERE node.id=children.id AND node.run_id=$1`, run.ID, source.ID, target.ID); err != nil {
		return fmt.Errorf("preserve merged topic children: %w", err)
	}

	return nil
}

func mergedMatchingSynonyms(source, target *models.TaxonomyNode) ([]string, error) {
	aliases := make(map[string]string)

	add := func(label string) {
		key := topicLabelKey(label)
		if key != topicLabelKey(target.Label) {
			if _, ok := aliases[key]; !ok {
				aliases[key] = label
			}
		}
	}
	for _, alias := range target.MatchingSynonyms {
		add(alias)
	}

	add(source.Label)

	for _, alias := range source.MatchingSynonyms {
		add(alias)
	}

	if len(aliases) > models.MaxCuratedTaxonomySynonyms {
		return nil, huberrors.NewValidationError("matching_synonyms", fmt.Sprintf(
			"a merged topic supports at most %d active matching names; change the destination label to replace its matching vocabulary",
			models.MaxCuratedTaxonomySynonyms))
	}

	result := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if utf8.RuneCountInString(alias) > models.MaxTaxonomyTopicLabelRunes {
			return nil, huberrors.NewValidationError("matching_synonyms", "matching synonyms must not exceed 2048 characters")
		}

		result = append(result, alias)
	}

	sort.Strings(result)

	return result, nil
}
