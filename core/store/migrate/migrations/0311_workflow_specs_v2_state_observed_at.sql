-- +goose Up
-- Unix-seconds time (T) of the last workflow state fact the node emitted for
-- this spec. Persisted so a deleted workflow's level-0 tombstone fact can keep
-- being re-emitted with the identical event ID after the row's payload is gone.
-- 0 means no state fact has been emitted.
ALTER TABLE workflow_specs_v2 ADD COLUMN state_observed_at bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE workflow_specs_v2 DROP COLUMN state_observed_at;
