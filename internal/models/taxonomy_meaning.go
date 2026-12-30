package models

import (
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// TaxonomyMeaningKey is the comparison key for "the same topic meaning": NFKC, Unicode case folding
// and collapsed whitespace. Discovery validation and publication must use the same key, or a proposal
// accepted by one could duplicate a curated label under the other.
func TaxonomyMeaningKey(label string) string {
	return strings.Join(strings.Fields(cases.Fold().String(norm.NFKC.String(label))), " ")
}
