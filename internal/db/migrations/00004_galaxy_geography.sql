-- +goose Up
-- Give the galaxy a geography (see docs/world.md "Scale", docs/discovery.md):
-- sectors get a place, and gates and map features join them. All positions are
-- absolute galaxy coordinates, the same space objects live in. The spiral arms
-- themselves are scenery and not stored (server/internal/galaxy).

-- x/y is the sector's centre. An existing sector defaults to the galactic centre,
-- which is where its objects already are, so an old world stays consistent until
-- it is re-seeded. common_knowledge = every character knows it from the start.
ALTER TABLE sectors
    ADD COLUMN x                BIGINT   NOT NULL DEFAULT 0,
    ADD COLUMN y                BIGINT   NOT NULL DEFAULT 0,
    ADD COLUMN danger           SMALLINT NOT NULL DEFAULT 0 CHECK (danger BETWEEN 0 AND 10),
    ADD COLUMN faction_key      TEXT,
    ADD COLUMN common_knowledge BOOLEAN  NOT NULL DEFAULT TRUE;

-- Jump gate: links two sectors, with one end in each. Whether a gate is known
-- follows from its sectors, so it carries no flag of its own.
CREATE TABLE jump_gates (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sector_a_id BIGINT NOT NULL REFERENCES sectors(id) ON DELETE CASCADE,
    sector_b_id BIGINT NOT NULL REFERENCES sectors(id) ON DELETE CASCADE,
    a_x         BIGINT NOT NULL,
    a_y         BIGINT NOT NULL,
    b_x         BIGINT NOT NULL,
    b_y         BIGINT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (sector_a_id <> sector_b_id)
);
CREATE INDEX jump_gates_sector_a_id_idx ON jump_gates (sector_a_id);
CREATE INDEX jump_gates_sector_b_id_idx ON jump_gates (sector_b_id);

-- Map feature: a place worth knowing within a sector (kind: station,
-- asteroid_field, ...). radius 0 = a single point; richness 0 = not applicable.
-- common_knowledge defaults to FALSE: forgetting the flag must hide a secret
-- rather than give it away.
CREATE TABLE map_features (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sector_id        BIGINT   NOT NULL REFERENCES sectors(id) ON DELETE CASCADE,
    kind             TEXT     NOT NULL,
    name             TEXT     NOT NULL,
    x                BIGINT   NOT NULL,
    y                BIGINT   NOT NULL,
    radius           BIGINT   NOT NULL DEFAULT 0 CHECK (radius >= 0),
    richness         SMALLINT NOT NULL DEFAULT 0 CHECK (richness BETWEEN 0 AND 10),
    common_knowledge BOOLEAN  NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX map_features_sector_id_idx ON map_features (sector_id);

-- +goose Down
DROP TABLE IF EXISTS map_features;
DROP TABLE IF EXISTS jump_gates;
ALTER TABLE sectors
    DROP COLUMN common_knowledge,
    DROP COLUMN faction_key,
    DROP COLUMN danger,
    DROP COLUMN y,
    DROP COLUMN x;
