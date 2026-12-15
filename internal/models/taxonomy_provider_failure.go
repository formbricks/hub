package models

// IsPermanentTaxonomyProviderFailure identifies bounded configuration/request failures.
// These must stop the job rather than entering recoverable provider-outage backoff.
func IsPermanentTaxonomyProviderFailure(status TaxonomyClassifyStatus, reason *string) bool {
	if status != TaxonomyClassifyUnsupported || reason == nil {
		return false
	}

	switch *reason {
	case "provider_invalid_request", "unsupported_schema", "provider_authentication", "provider_permission":
		return true
	default:
		return false
	}
}
