-- +goose Up
-- Module fitting (see docs/modules.md): what the catalog says about a module, armour as
-- a layer of its own, and spare modules in the hold.

ALTER TABLE module_types
    ADD COLUMN tier         TEXT   NOT NULL DEFAULT 'common',  -- common / advanced / rare
    ADD COLUMN volume       BIGINT NOT NULL DEFAULT 0,         -- as cargo
    ADD COLUMN module_group TEXT   NOT NULL DEFAULT '',        -- power / engine / defence / weapon / sensor / cargo
    ADD COLUMN family       TEXT   NOT NULL DEFAULT '',        -- the same for all tiers and sizes
    ADD COLUMN description  TEXT   NOT NULL DEFAULT '';

-- NULL = undamaged, as for health and shield.
ALTER TABLE objects ADD COLUMN armour INT;

-- Spare modules in an object's hold, one row per module type. Kept apart from
-- object_items because they refer to another catalog table.
CREATE TABLE object_stored_modules (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    object_id      BIGINT NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
    module_type_id INT    NOT NULL REFERENCES module_types(id),
    quantity       BIGINT NOT NULL CHECK (quantity > 0),
    UNIQUE (object_id, module_type_id)
);

-- One module per slot. Nothing enforced that so far: where two modules share a slot, the
-- older one keeps it and the others move behind the last used one. The ship flies on
-- unchanged, even if it then has more modules than slots.
WITH placed AS (
    SELECT id, object_id, slot_kind,
           row_number() OVER (PARTITION BY object_id, slot_kind, slot_index ORDER BY id) AS nth,
           max(slot_index) OVER (PARTITION BY object_id, slot_kind) AS last_index
      FROM object_modules
), moved AS (
    SELECT id, last_index + row_number() OVER (PARTITION BY object_id, slot_kind ORDER BY id) AS new_index
      FROM placed WHERE nth > 1
)
UPDATE object_modules om SET slot_index = moved.new_index FROM moved WHERE om.id = moved.id;

CREATE UNIQUE INDEX object_modules_slot_idx ON object_modules (object_id, slot_kind, slot_index);

-- +goose Down
-- Spare modules and armour damage are lost: the older schema has no place for them.
-- Module types that only the newer catalog knows stay, because fittings refer to them.
DROP INDEX IF EXISTS object_modules_slot_idx;
DROP TABLE IF EXISTS object_stored_modules;
ALTER TABLE objects DROP COLUMN armour;
ALTER TABLE module_types
    DROP COLUMN description,
    DROP COLUMN family,
    DROP COLUMN module_group,
    DROP COLUMN volume,
    DROP COLUMN tier;
