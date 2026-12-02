-- +goose Up
-- +goose StatementBegin
-- Prune checks whether any live object references a slab, keyed by sia_slab_id.
-- The unique index leads with sia_object_id, so without this index each check
-- scans the whole link table.
CREATE INDEX IF NOT EXISTS idx_sia_object_slabs_slab_id ON sia_object_slabs(sia_slab_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_sia_object_slabs_slab_id;
-- +goose StatementEnd
