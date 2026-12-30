package repository

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// Reserve worst-case JSON escaping for a complete context, original, translation,
// question and identities, plus envelope syntax. This never reserves provider tokens.
const taxonomyVocabularyByteLimit = models.TaxonomyClassifyBodyBytes -
	6*(models.TaxonomyClassifyContextBytes+2*models.TaxonomyClassifyTextBytes+models.TaxonomyClassifyQuestionChars+
		2*models.TaxonomyClassifyIdentityChars) - 4096

func requireCuratedVocabularyCapacity(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) error {
	if run.ScopeType != models.TaxonomyScopeTypeDirectory {
		return nil
	}

	consume := newVocabularyBudget()

	rows, err := transaction.Query(ctx, `SELECT node.id,CASE WHEN parent.node_type='root' THEN NULL ELSE node.parent_id END,
 node.label,node.matching_synonyms FROM taxonomy_nodes node JOIN taxonomy_runs run ON run.id=node.run_id
 JOIN taxonomy_nodes parent ON parent.id=node.parent_id AND parent.run_id=node.run_id
 WHERE run.id=$1 AND run.tenant_id=$2 AND node.removed_at IS NULL AND node.node_type<>'root' ORDER BY node.id`, run.ID, run.TenantID)
	if err != nil {
		return fmt.Errorf("read curated vocabulary capacity: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var topic models.TaxonomyClassifyTopic
		if err := rows.Scan(&topic.ID, &topic.ParentID, &topic.Label, &topic.Aliases); err != nil {
			return fmt.Errorf("scan curated vocabulary capacity: %w", err)
		}

		if err := consume(topic); err != nil {
			return err
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate curated vocabulary capacity: %w", err)
	}

	rows.Close()

	rows, err = transaction.Query(ctx, `SELECT DISTINCT label FROM taxonomy_topic_exclusions
 WHERE run_id=$1 AND tenant_id=$2 ORDER BY label`, run.ID, run.TenantID)
	if err != nil {
		return fmt.Errorf("read removed vocabulary capacity: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return fmt.Errorf("scan removed vocabulary capacity: %w", err)
		}

		if err := consume(label); err != nil {
			return err
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate removed vocabulary capacity: %w", err)
	}

	return nil
}

// newVocabularyBudget returns a meter of the encoded vocabulary limit: each call consumes one
// entry and fails with a validation error once the limit is passed.
func newVocabularyBudget() func(value any) error {
	remaining := taxonomyVocabularyByteLimit

	return func(value any) error {
		raw, err := json.Marshal(value, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.AllowInvalidUTF8(false))
		if err != nil {
			return fmt.Errorf("measure curated vocabulary: %w", err)
		}

		remaining -= len(raw) + 1 // Include an array separator for each entry.
		if remaining < 0 {
			return huberrors.NewValidationError("label",
				"encoded vocabulary exceeds processing capacity; replace matching names or apply a reviewed Start over draft")
		}

		return nil
	}
}

// curatedVocabularyFits applies the topic count and encoded vocabulary limits to a vocabulary
// already read in this transaction, measured as requireCuratedVocabularyCapacity measures the
// stored one, plus additions.
func curatedVocabularyFits(live []models.TaxonomyClassifyTopic, exclusions []string,
	additions []models.TaxonomyClassifyTopic,
) (bool, error) {
	if len(live)+len(additions) > models.MaxCuratedTaxonomyTopics {
		return false, nil
	}

	consume := newVocabularyBudget()

	for _, entries := range [][]models.TaxonomyClassifyTopic{additions, live} {
		for _, topic := range entries {
			if err := consume(topic); err != nil {
				return vocabularyOverBudget(err)
			}
		}
	}

	for _, label := range exclusions {
		if err := consume(label); err != nil {
			return vocabularyOverBudget(err)
		}
	}

	return true, nil
}

func vocabularyOverBudget(err error) (bool, error) {
	if _, ok := errors.AsType[*huberrors.ValidationError](err); ok {
		return false, nil
	}

	return false, err
}
