package repository

// taxonomyOriginalAnswerTextSQL is the original respondent text, never a translation or an
// option label. Source-provided question identity establishes open text; collected identity is
// required for write-ins. A plain text mapping from another API/CSV source is explicit input.
// Ambiguous historical survey mappings stay excluded until the source can recover provenance.
// Keep this in sync with models.FeedbackRecord.TaxonomyAnswerText.
const taxonomyOriginalAnswerTextSQL = `taxonomy_original_answer_text(fr)`

const taxonomyEligibleOriginalTextSQL = `NULLIF(btrim((` + taxonomyOriginalAnswerTextSQL + `), ` + trimSpaceCharactersSQL + `), '')`

// A retained translation describes value_text. Use it only when that is the selected original,
// with byte-exact comparison matching the Go embedding builder even under a custom collation.
const taxonomyOriginalTranslationSQL = `CASE WHEN (` + taxonomyOriginalAnswerTextSQL + `) COLLATE "C" = fr.value_text COLLATE "C"
 THEN fr.value_text_translated END`
