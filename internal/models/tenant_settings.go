package models

import "time"

// OptionalTimestamp distinguishes an omitted comparison from an explicit missing-row expectation.
type OptionalTimestamp = Optional[time.Time]

// EnrichmentSettings is the typed contents of the tenant_settings.settings JSONB
// column. Every field is optional and falls back to a documented default applied
// by the service when absent. This is the forward-compatible surface for
// tenant-scoped enrichment configuration: add new settings as fields here, no
// schema migration required.
type EnrichmentSettings struct {
	// TaxonomyAutomationEnabled is opt-in. Nil means disabled; pausing preserves the live curated tree.
	TaxonomyAutomationEnabled *bool `json:"taxonomy_automation_enabled,omitempty"`
	// TargetLanguage is the normalized BCP-47 locale (e.g. "en-US") that language
	// enrichment translates feedback records and topic labels into. An empty
	// string means "not configured"; consumers decide the fallback behavior.
	TargetLanguage string `json:"target_language,omitempty"`
	// SentimentEnabled is the per-directory switch for sentiment enrichment (ENG-1529).
	// It is tri-state: absent (nil) means "use the default", which is enabled — so a tenant
	// is enriched unless it has explicitly switched sentiment off. The deployment-level
	// SENTIMENT_PROVIDER/MODEL gate still applies globally on top of this.
	SentimentEnabled *bool `json:"sentiment_enabled,omitempty"`
	// EmotionsEnabled is the per-directory switch for emotion enrichment (ENG-1573), tri-state
	// like SentimentEnabled: absent (nil) means the default (enabled), so a tenant is enriched
	// unless it has explicitly switched emotions off. The deployment-level EMOTIONS_PROVIDER/MODEL
	// gate still applies globally on top of this.
	EmotionsEnabled *bool `json:"emotions_enabled,omitempty"`
}

// SentimentEnrichmentEnabled reports whether sentiment enrichment is enabled for the tenant,
// defaulting to true when unset (opt-out). It only governs the per-directory switch; the
// deployment-level provider/model gate is checked separately.
func (s EnrichmentSettings) SentimentEnrichmentEnabled() bool {
	return s.SentimentEnabled == nil || *s.SentimentEnabled
}

// EmotionsEnrichmentEnabled reports whether emotion enrichment is enabled for the tenant,
// defaulting to true when unset (opt-out). It only governs the per-directory switch; the
// deployment-level provider/model gate is checked separately.
func (s EnrichmentSettings) EmotionsEnrichmentEnabled() bool {
	return s.EmotionsEnabled == nil || *s.EmotionsEnabled
}

// TenantSettings is a tenant's persisted settings. It doubles as the API response
// body for the settings endpoints. tenant_id is the natural key and is never
// shared across tenants.
type TenantSettings struct {
	UpdatedAt *time.Time         `json:"updated_at"`
	TenantID  string             `json:"tenant_id"`
	Settings  EnrichmentSettings `json:"settings"`
}

// UpdateTenantSettingsRequest is the body for PUT /v1/tenants/{tenant_id}/settings.
// The tenant_id comes from the path, never the body, so a request can only ever
// address its own tenant. PUT replaces regular settings; omitted automation without a comparison is preserved.
type UpdateTenantSettingsRequest struct {
	TaxonomyAutomationExpectedUpdatedAt OptionalTimestamp `json:"taxonomy_automation_expected_updated_at"`
	// TaxonomyAutomationEnabled changes the opt-in with its comparison; omitting both preserves it.
	TaxonomyAutomationEnabled Optional[bool] `json:"taxonomy_automation_enabled"`
	TargetLanguage            string         `json:"target_language"             validate:"omitempty,no_null_bytes,max=35"`
	// SentimentEnabled toggles sentiment enrichment for the tenant. As a full replace, an
	// omitted member clears it back to the default (enabled).
	SentimentEnabled *bool `json:"sentiment_enabled" validate:"omitempty"`
	// EmotionsEnabled toggles emotion enrichment for the tenant. As a full replace, an omitted
	// member clears it back to the default (enabled).
	EmotionsEnabled *bool `json:"emotions_enabled" validate:"omitempty"`
}

// PatchTenantSettingsRequest is the body for PATCH /v1/tenants/{tenant_id}/settings.
// PATCH is an RFC 7396 JSON Merge Patch, not a full replace: for each member, a
// concrete value sets that setting, an explicit JSON null removes it, and an
// omitted member is left unchanged. Optional captures those three states (a plain
// pointer cannot tell absent from null). Values are validated and normalized by
// the service. tenant_id comes from the path, never the body.
type PatchTenantSettingsRequest struct {
	TaxonomyAutomationExpectedUpdatedAt OptionalTimestamp `json:"taxonomy_automation_expected_updated_at"`
	// TaxonomyAutomationEnabled uses null to restore the disabled default and omission to preserve it.
	TaxonomyAutomationEnabled Optional[bool]   `json:"taxonomy_automation_enabled"`
	TargetLanguage            Optional[string] `json:"target_language"`
	// SentimentEnabled toggles sentiment enrichment: a concrete value sets it, an explicit
	// null restores the default (enabled), an omitted member leaves it unchanged.
	SentimentEnabled Optional[bool] `json:"sentiment_enabled"`
	// EmotionsEnabled toggles emotion enrichment: a concrete value sets it, an explicit null
	// restores the default (enabled), an omitted member leaves it unchanged.
	EmotionsEnabled Optional[bool] `json:"emotions_enabled"`
}
