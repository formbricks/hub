package repository

import (
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// One canonical sibling-name comparison for add, move and merge.
func topicLabelKey(label string) string {
	return cases.Fold().String(norm.NFC.String(label))
}
