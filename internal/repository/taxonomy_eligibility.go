package repository

// taxonomyOriginalAnswerTextSQL is the original respondent text, never a translation or an
// option label. Source-provided question identity establishes open text; collected identity is
// required for write-ins. A plain text mapping from another API/CSV source is explicit input.
// Ambiguous historical survey mappings stay excluded until the source can recover provenance.
// Keep this in sync with models.FeedbackRecord.TaxonomyAnswerText.
const taxonomyOriginalAnswerTextSQL = `taxonomy_original_answer_text(fr)`

const taxonomyEligibleOriginalTextSQL = `NULLIF(btrim((` + taxonomyOriginalAnswerTextSQL + `), ` + trimSpaceCharactersSQL + `), '')`
