-- +goose Up
-- Translation enrichment is display metadata, never a new original or a classifier input change.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION taxonomy_classification_input_hash(fr feedback_records) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(jsonb_build_array(taxonomy_original_answer_text(fr),fr.field_label)::text,'UTF8')),'hex');
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION taxonomy_classification_input_hash(fr feedback_records) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(jsonb_build_array(taxonomy_original_answer_text(fr),fr.field_label,
 fr.value_text_translated)::text,'UTF8')),'hex');
$$;
-- +goose StatementEnd
