package repository

// taxonomyOriginalAnswerTextSQL is the original respondent text, never a translation or an
// option label. Source-provided question identity establishes open text; collected identity is
// required for write-ins. A plain text mapping from another API/CSV source is explicit input.
// Ambiguous historical survey mappings stay excluded until the source can recover provenance.
// Keep this in sync with models.FeedbackRecord.TaxonomyAnswerText.
const taxonomyOriginalAnswerTextSQL = `CASE
	WHEN fr.metadata->>'question_type' = 'openText' THEN fr.value_text
	WHEN fr.metadata->>'answer_origin' = 'write_in'
	 AND fr.metadata->>'question_type' IN ('multipleChoiceSingle', 'multipleChoiceMulti') THEN fr.value_text
	WHEN fr.metadata->>'answer_origin' = 'write_in'
	 AND fr.metadata->>'question_type' = 'ranking'
	 AND jsonb_typeof(fr.metadata->'other_text') = 'string' THEN fr.metadata->>'other_text'
	WHEN fr.source_type <> 'formbricks_survey' AND fr.field_type = 'text'
	 AND NULLIF(fr.metadata->>'question_type', '') IS NULL THEN fr.value_text
	ELSE NULL END`

const taxonomyEligibleOriginalTextSQL = `NULLIF(btrim((` + taxonomyOriginalAnswerTextSQL + `), ` + trimSpaceCharactersSQL + `), '')`
