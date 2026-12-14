package models

// TaxonomyGenerationFieldLabelChars retains the existing public generation label bound.
const TaxonomyGenerationFieldLabelChars = 2048

// InitialTaxonomyGenerationInput contains server-authorized admission and deployment/test settings.
// MinimumAnswerCount is trusted configuration, never decoded from the public request body.
type InitialTaxonomyGenerationInput struct {
	TenantID           string
	ActorID            string
	FieldLabel         *string
	EmbeddingModel     string
	MinimumAnswerCount int
}
