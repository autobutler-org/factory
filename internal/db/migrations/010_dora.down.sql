ALTER TABLE work_items DROP COLUMN fixes_output_id, DROP COLUMN kind;
ALTER TABLE work_outputs DROP COLUMN merged_at, DROP COLUMN first_commit_at;
DROP TABLE change_failures;
DROP TABLE output_deployments;
DROP TABLE deployments;
