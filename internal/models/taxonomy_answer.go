package models

import (
	"encoding/json"
	"strings"
)

// TaxonomyAnswerText returns eligible original respondent content. Labels, rank numbers and
// translations cannot establish eligibility. Unknown historical survey mappings are excluded.
// The SQL twin is repository.taxonomyOriginalAnswerTextSQL, used by all bulk selectors.
func (r *FeedbackRecord) TaxonomyAnswerText() *string {
	if r == nil {
		return nil
	}

	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(r.Metadata, &metadata); err != nil {
		// Non-object legacy metadata carries no source provenance.
		metadata = nil
	}

	read := func(key string) string {
		var value string
		if err := json.Unmarshal(metadata[key], &value); err != nil {
			return ""
		}

		return value
	}

	var questionType string
	if raw := metadata["question_type"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &questionType); err != nil {
			return nil
		}
	}

	var text *string

	switch {
	case questionType == "openText":
		text = r.ValueText
	case read("answer_origin") == "write_in" && (questionType == "multipleChoiceSingle" || questionType == "multipleChoiceMulti"):
		text = r.ValueText
	case read("answer_origin") == "write_in" && questionType == "ranking":
		original := read("other_text")
		text = &original
	case r.SourceType != "formbricks_survey" && r.FieldType == FieldTypeText && questionType == "":
		text = r.ValueText
	}

	if text == nil || strings.TrimSpace(*text) == "" {
		return nil
	}

	return text
}
