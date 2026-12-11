-- +goose NO TRANSACTION
-- +goose Up
-- Cold display counts scan excluded entries, independently of the eligible answer history size.
CREATE INDEX CONCURRENTLY feedback_records_taxonomy_excluded_originals
 ON feedback_records(tenant_id) WHERE NULLIF(btrim(taxonomy_original_answer_text(feedback_records),
 U&'\0009\000A\000B\000C\000D\0020' ||
 U&'\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A' ||
 U&'\2028\2029\202F\205F\3000'), '') IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY feedback_records_taxonomy_excluded_originals;
