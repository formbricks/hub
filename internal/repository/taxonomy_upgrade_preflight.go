package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyUpgradePreflight reports only operator metadata, never source or vocabulary text.
type TaxonomyUpgradePreflight struct {
	RunID       uuid.UUID `json:"run_id"`
	Ready       bool      `json:"ready"`
	Remediation string    `json:"remediation"`
}

// PreflightTaxonomyUpgrade checks one explicitly selected live tree without changing its history.
func (r *TaxonomyRepository) PreflightTaxonomyUpgrade(
	ctx context.Context, tenantID string, expectedRunID uuid.UUID,
) (*TaxonomyUpgradePreflight, error) {
	var result *TaxonomyUpgradePreflight

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveDirectoryRun(ctx, transaction, tenantID)
		if err != nil {
			return err
		}

		if run.ID != expectedRunID {
			return huberrors.NewConflictError("the selected live tree changed; review its current identity before preflight")
		}

		if _, err := transaction.Exec(ctx, `SAVEPOINT taxonomy_upgrade_preflight`); err != nil {
			return fmt.Errorf("begin taxonomy upgrade rehearsal: %w", err)
		}

		checkErr := adoptLegacyTopicExclusions(ctx, transaction, run)
		if checkErr == nil {
			checkErr = checkUpgradeVocabularyLimits(ctx, transaction, run)
		}

		if checkErr == nil {
			checkErr = requireCuratedVocabularyCapacity(ctx, transaction, run)
		}

		// Rehearse the exact adoption path, then undo every write on either outcome.
		if _, err := transaction.Exec(ctx, `ROLLBACK TO SAVEPOINT taxonomy_upgrade_preflight`); err != nil {
			return fmt.Errorf("restore taxonomy upgrade rehearsal: %w", err)
		}

		if _, err := transaction.Exec(ctx, `RELEASE SAVEPOINT taxonomy_upgrade_preflight`); err != nil {
			return fmt.Errorf("finish taxonomy upgrade rehearsal: %w", err)
		}

		if checkErr != nil && !errors.Is(checkErr, huberrors.ErrValidation) {
			return checkErr
		}

		result = &TaxonomyUpgradePreflight{RunID: run.ID, Ready: checkErr == nil, Remediation: "none"}
		if checkErr != nil {
			result.Remediation = "reviewed_start_over"
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("preflight taxonomy upgrade: %w", err)
	}

	return result, nil
}

func checkUpgradeVocabularyLimits(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) error {
	var supported bool

	err := transaction.QueryRow(ctx, `WITH topics AS MATERIALIZED (
 SELECT label,matching_synonyms FROM taxonomy_nodes WHERE run_id=$1 AND removed_at IS NULL AND node_type<>'root'
 ), history AS MATERIALIZED (
 SELECT label FROM taxonomy_topic_exclusions WHERE run_id=$1 AND tenant_id=$2
 ) SELECT (SELECT count(*) FROM topics)<=$3
 AND NOT EXISTS(SELECT 1 FROM topics WHERE cardinality(matching_synonyms)>$4 OR char_length(label)>$5)
 AND NOT EXISTS(SELECT 1 FROM topics CROSS JOIN LATERAL unnest(matching_synonyms) alias WHERE char_length(alias)>$5)
 AND (SELECT count(DISTINCT label) FROM history)<=$6 AND (SELECT count(*) FROM history)<=$7
 AND (SELECT COALESCE(sum(octet_length(label)),0) FROM history)<=$8
 AND NOT EXISTS(SELECT 1 FROM history WHERE char_length(label)>$5)`, run.ID, run.TenantID,
		models.TaxonomyClassifyTopicLimit, models.TaxonomyClassifyAliasLimit, models.TaxonomyClassifyLabelCharacters,
		models.TaxonomyDiscoveryExclusionLimit, models.MaxTaxonomyExclusionTerms, models.MaxTaxonomyExclusionBytes).Scan(&supported)
	if err != nil {
		return fmt.Errorf("inspect stored taxonomy processing limits: %w", err)
	}

	if !supported {
		return huberrors.NewValidationError("run_id", "stored taxonomy vocabulary exceeds the supported upgrade processing limits")
	}

	return nil
}
