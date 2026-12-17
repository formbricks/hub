package service

import (
	"strings"

	"github.com/formbricks/hub/internal/models"
)

func readComputeProvenance(provider, model *string, wire *map[string]*int64) (map[string]int64, error) {
	if provider == nil || model == nil || wire == nil ||
		len(*provider) > models.TaxonomyClassifyMetadataBytes || len(*model) > models.TaxonomyClassifyMetadataBytes ||
		len(*wire) > models.TaxonomyClassifyUsageDimensions ||
		strings.ContainsRune(*provider, 0) || strings.ContainsRune(*model, 0) {
		return nil, ErrTaxonomyComputeInvalidResponse
	}

	usage := make(map[string]int64, len(*wire))
	for key, count := range *wire {
		if !classificationUsageKeyValid(key) || count == nil || *count < 0 || *count > models.TaxonomyClassifyUsageMaxCount {
			return nil, ErrTaxonomyComputeInvalidResponse
		}

		usage[key] = *count
	}

	return usage, nil
}

func computeFailureValid(status models.TaxonomyClassifyStatus, reason *string) bool {
	if (status != models.TaxonomyClassifyFailed && status != models.TaxonomyClassifyUnsupported &&
		status != models.TaxonomyClassifyIncomplete) || reason == nil {
		return false
	}

	if models.IsPermanentTaxonomyProviderFailure(status, reason) {
		return true
	}
	// These are the shared bounded-compute failure categories, never upstream exception text.
	switch *reason {
	case "per_answer_processing_disabled", "context_budget_exceeded", "processing_budget_exhausted", "processing_deadline_exceeded",
		"provider_unavailable", "provider_truncated", "provider_incomplete", "invalid_output", "output_over_limit",
		"invalid_topic", "invalid_evidence", "redacted_evidence",
		"retrieval_input_limit", "retrieval_unavailable", "invalid_retrieval_output":
		return true
	default:
		return false
	}
}
