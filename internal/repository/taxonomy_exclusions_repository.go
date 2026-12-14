package repository

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

type topicExclusion struct {
	topicID uuid.UUID
	label   string
	hash    string
}

// Snapshot current, original, renamed and merged vocabulary before the subtree becomes invisible.
func readRemovalVocabulary(
	ctx context.Context, transaction tenantWriteTx, runID uuid.UUID, topicIDs []uuid.UUID,
) ([]topicExclusion, error) {
	rows, err := transaction.Query(ctx, `WITH RECURSIVE removed_subtree AS (`+removedTopicSubtreeSQL+`
	), meaning_nodes AS (
		SELECT node.id,node.label,node.original_label,node.matching_synonyms FROM taxonomy_nodes node WHERE node.run_id=$1 AND (
			node.id IN (SELECT id FROM removed_subtree) OR node.id IN (
				SELECT source_topic_id FROM taxonomy_topic_redirects WHERE run_id=$1 AND target_topic_id IN (SELECT id FROM removed_subtree)
			)
		)
	), event_values AS (
		SELECT event.node_id AS id,value.data FROM taxonomy_node_events event
		JOIN meaning_nodes node ON node.id=event.node_id AND event.run_id=$1
		CROSS JOIN LATERAL (VALUES(event.old_value),(event.new_value)) value(data)
	), vocabulary AS (
		SELECT id,label FROM meaning_nodes
		UNION SELECT id,original_label FROM meaning_nodes
		UNION SELECT id,unnest(matching_synonyms) FROM meaning_nodes
		UNION SELECT id,data->>'label' FROM event_values WHERE jsonb_typeof(data->'label')='string'
		UNION SELECT id,alias #>> '{}' FROM event_values
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(data->'matching_synonyms')='array'
			THEN data->'matching_synonyms' ELSE '[]'::jsonb END) alias
		WHERE jsonb_typeof(alias)='string'
	) SELECT id,label FROM vocabulary WHERE label IS NOT NULL AND btrim(label)<>''
	ORDER BY id,label LIMIT $3`, runID, topicIDs, models.MaxTaxonomyExclusionTerms+1)
	if err != nil {
		return nil, fmt.Errorf("read removed topic vocabulary: %w", err)
	}
	defer rows.Close()

	terms := make([]topicExclusion, 0)
	seen := make(map[string]struct{})
	bytes := 0

	visited := 0
	for rows.Next() {
		visited++
		if visited > models.MaxTaxonomyExclusionTerms {
			return nil, huberrors.NewValidationError("topic_id", "topic removal history exceeds the supported processing limit")
		}

		var term topicExclusion
		if err := rows.Scan(&term.topicID, &term.label); err != nil {
			return nil, fmt.Errorf("scan removed topic vocabulary: %w", err)
		}

		term.label = strings.TrimSpace(term.label)
		if term.label == "" {
			continue
		}

		term.hash = topicLabelHash(term.label)

		key := term.topicID.String() + term.hash
		if _, ok := seen[key]; ok {
			continue
		}

		seen[key] = struct{}{}

		bytes += len(term.label)
		if len(terms) >= models.MaxTaxonomyExclusionTerms || bytes > models.MaxTaxonomyExclusionBytes {
			return nil, huberrors.NewValidationError("topic_id", "topic removal history exceeds the supported processing limit")
		}

		terms = append(terms, term)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate removed topic vocabulary: %w", err)
	}

	return terms, nil
}

func persistTopicExclusions(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, topicIDs ...uuid.UUID) error {
	terms, err := readRemovalVocabulary(ctx, transaction, run.ID, topicIDs)
	if err != nil {
		return err
	}

	const batchSize = 250
	for offset := 0; offset < len(terms); offset += batchSize {
		batch := terms[offset:min(offset+batchSize, len(terms))]
		ids := make([]uuid.UUID, len(batch))
		labels := make([]string, len(batch))

		hashes := make([]string, len(batch))
		for index, term := range batch {
			ids[index], labels[index], hashes[index] = term.topicID, term.label, term.hash
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_topic_exclusions(run_id,tenant_id,topic_id,label,label_hash)
			SELECT $1,$2,terms.topic_id,terms.label,terms.label_hash
			FROM unnest($3::uuid[],$4::text[],$5::text[]) terms(topic_id,label,label_hash)
			ON CONFLICT (run_id,topic_id,label_hash) DO NOTHING`, run.ID, run.TenantID, ids, labels, hashes); err != nil {
			return fmt.Errorf("save removed topic vocabulary: %w", err)
		}
	}

	var count, bytes, concepts int64
	if err := transaction.QueryRow(ctx, `SELECT count(*),COALESCE(sum(octet_length(label)),0),count(DISTINCT label)
		FROM taxonomy_topic_exclusions WHERE run_id=$1 AND tenant_id=$2`, run.ID, run.TenantID).Scan(&count, &bytes, &concepts); err != nil {
		return fmt.Errorf("measure removed topic vocabulary: %w", err)
	}

	if count > models.MaxTaxonomyExclusionTerms || bytes > models.MaxTaxonomyExclusionBytes {
		return huberrors.NewValidationError("topic_id", "tree removal history exceeds the supported processing limit")
	}

	if concepts > models.TaxonomyDiscoveryExclusionLimit {
		return huberrors.NewValidationError("topic_id",
			"tree removal history exceeds 10000 complete discovery concepts; apply a reviewed Start over draft before adding more exclusions")
	}

	return nil
}

func requireUnexcludedTopicLabel(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, label string) error {
	var excluded bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_topic_exclusions
		WHERE run_id=$1 AND tenant_id=$2 AND label_hash=$3)`, run.ID, run.TenantID, topicLabelHash(label)).Scan(&excluded); err != nil {
		return fmt.Errorf("check removed topic vocabulary: %w", err)
	}

	if excluded {
		return huberrors.NewConflictError("this label belongs to a removed topic; its meaning stays excluded until Start over is applied")
	}

	return nil
}
