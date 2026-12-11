package huberrors

import "github.com/google/uuid"

// TaxonomyAdmissionError binds a failed preparation to the run that was actually observed.
// Its diagnostic is safe for operator logs; callers can inspect the underlying error separately.
type TaxonomyAdmissionError struct {
	RunID      uuid.UUID
	Generation int64
	cause      error
}

// NewTaxonomyAdmissionError retains snapshot identity across the separate retry transaction.
func NewTaxonomyAdmissionError(runID uuid.UUID, cause error) *TaxonomyAdmissionError {
	return &TaxonomyAdmissionError{RunID: runID, cause: cause}
}

func (e *TaxonomyAdmissionError) Error() string { return "taxonomy admission snapshot is unavailable" }

// Unwrap preserves conflict/cancellation classification without exposing provider or source text.
func (e *TaxonomyAdmissionError) Unwrap() error { return e.cause }
