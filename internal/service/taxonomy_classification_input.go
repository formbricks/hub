package service

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

const classificationStringQuoteBytes = 2

func consumeClassificationString(remaining *int, value string) error {
	if len(value) > *remaining-classificationStringQuoteBytes {
		return ErrTaxonomyComputeInputLimit
	}

	*remaining -= len(value) + classificationStringQuoteBytes

	return nil
}

func classificationTextBounds(value string, characters int, nonblank bool, remaining *int) error {
	if err := consumeClassificationString(remaining, value); err != nil {
		return err
	}

	if len(value) > characters*utf8.UTFMax {
		return ErrTaxonomyComputeInputLimit
	}

	if !utf8.ValidString(value) || (nonblank && strings.TrimSpace(value) == "") {
		return ErrTaxonomyComputeInvalidInput
	}

	if utf8.RuneCountInString(value) > characters {
		return ErrTaxonomyComputeInputLimit
	}

	return nil
}

func validateClassificationRequest(input models.TaxonomyClassifyRequest) error {
	if input.TreeID == uuid.Nil || input.TreeRevision < 1 || len(input.Records) == 0 || input.Context.Revision < 0 {
		return ErrTaxonomyComputeInvalidInput
	}

	if len(input.Records) > models.TaxonomyClassifyRecordLimit ||
		len(input.Topics) > models.TaxonomyClassifyTopicLimit ||
		len(input.Context.Document) > models.TaxonomyClassifyContextBytes {
		return ErrTaxonomyComputeInputLimit
	}

	remaining := models.TaxonomyClassifyBodyBytes
	if err := consumeClassificationString(&remaining, input.Context.Document); err != nil {
		return err
	}

	for _, value := range []string{input.TenantID, input.JobID} {
		if err := classificationTextBounds(value, models.TaxonomyClassifyIdentityChars, true, &remaining); err != nil {
			return err
		}
	}

	if input.Context.GraphID != nil {
		if err := classificationTextBounds(*input.Context.GraphID, models.TaxonomyClassifyIdentityChars, true, &remaining); err != nil {
			return err
		}
	} else if input.Context.Revision != 0 {
		return ErrTaxonomyComputeInvalidInput
	}

	if (input.Context.Revision == 0 && input.Context.Document != "") || !utf8.ValidString(input.Context.Document) {
		return ErrTaxonomyComputeInvalidInput
	}

	if err := validateClassificationTopics(input.Topics, &remaining); err != nil {
		return err
	}

	seen := make(map[uuid.UUID]struct{}, len(input.Records))
	for _, record := range input.Records {
		if _, exists := seen[record.ID]; exists || record.ID == uuid.Nil {
			return ErrTaxonomyComputeInvalidInput
		}

		seen[record.ID] = struct{}{}
		if len(record.Text) > models.TaxonomyClassifyTextBytes {
			return ErrTaxonomyComputeInputLimit
		}

		if err := consumeClassificationString(&remaining, record.Text); err != nil {
			return err
		}

		if !utf8.ValidString(record.Text) || strings.TrimSpace(record.Text) == "" {
			return ErrTaxonomyComputeInvalidInput
		}

		digest := sha256.Sum256([]byte(record.Text))
		if record.SourceHash != hex.EncodeToString(digest[:]) {
			return ErrTaxonomyComputeInvalidInput
		}

		if err := classificationTextBounds(record.Question, models.TaxonomyClassifyQuestionChars, false, &remaining); err != nil {
			return err
		}

		if record.Translation != nil {
			if err := classificationTextBounds(*record.Translation, models.TaxonomyClassifyTextBytes, false, &remaining); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateClassificationTopics(topics []models.TaxonomyClassifyTopic, remaining *int) error {
	parents := make(map[uuid.UUID]*uuid.UUID, len(topics))
	for _, topic := range topics {
		if _, duplicate := parents[topic.ID]; duplicate || topic.ID == uuid.Nil {
			return ErrTaxonomyComputeInvalidInput
		}

		parents[topic.ID] = topic.ParentID
		if err := classificationTextBounds(topic.Label, models.TaxonomyClassifyLabelCharacters, true, remaining); err != nil {
			return err
		}

		if len(topic.Aliases) > models.TaxonomyClassifyAliasLimit {
			return ErrTaxonomyComputeInputLimit
		}

		for _, alias := range topic.Aliases {
			if err := classificationTextBounds(alias, models.TaxonomyClassifyLabelCharacters, true, remaining); err != nil {
				return err
			}
		}
	}

	for _, topic := range topics {
		visited := map[uuid.UUID]struct{}{topic.ID: {}}
		for parent := topic.ParentID; parent != nil; parent = parents[*parent] {
			if len(visited) >= models.TaxonomyClassifyDepthLimit {
				return ErrTaxonomyComputeInvalidInput
			}

			if _, found := parents[*parent]; !found {
				return ErrTaxonomyComputeInvalidInput
			}

			if _, cycle := visited[*parent]; cycle {
				return ErrTaxonomyComputeInvalidInput
			}

			visited[*parent] = struct{}{}
		}
	}

	return nil
}
