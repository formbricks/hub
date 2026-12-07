package repository

import (
	"crypto/sha256"
	"encoding/hex"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// One canonical sibling-name comparison for add, move and merge.
func topicLabelKey(label string) string {
	return cases.Fold().String(norm.NFC.String(label))
}

func topicLabelHash(label string) string {
	digest := sha256.Sum256([]byte(topicLabelKey(label)))

	return hex.EncodeToString(digest[:])
}
