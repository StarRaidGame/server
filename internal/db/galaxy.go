package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/xuedi/starraid-server/internal/galaxy"
)

// LoadGalaxy reads the whole geography: every sector, jump gate and map feature,
// INCLUDING what is not common knowledge. Callers must filter before anything goes
// to a client (galaxy.Map.CommonKnowledge). Read once at boot: geography changes
// rarely, so the server answers map requests from memory.
func (p *Pool) LoadGalaxy(ctx context.Context) (galaxy.Map, error) {
	var m galaxy.Map
	var err error

	rows, _ := p.Query(ctx,
		`SELECT id, name, x, y, danger, COALESCE(faction_key, ''), common_knowledge
		   FROM sectors ORDER BY id`) // CollectRows reports a query error
	m.Sectors, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (s galaxy.Sector, err error) {
		err = row.Scan(&s.ID, &s.Name, &s.X, &s.Y, &s.Danger, &s.FactionKey, &s.CommonKnowledge)
		return s, err
	})
	if err != nil {
		return galaxy.Map{}, fmt.Errorf("db: load sectors: %w", err)
	}

	rows, _ = p.Query(ctx,
		`SELECT id, sector_a_id, sector_b_id, a_x, a_y, b_x, b_y FROM jump_gates ORDER BY id`)
	m.Gates, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (g galaxy.Gate, err error) {
		err = row.Scan(&g.ID, &g.SectorAID, &g.SectorBID, &g.AX, &g.AY, &g.BX, &g.BY)
		return g, err
	})
	if err != nil {
		return galaxy.Map{}, fmt.Errorf("db: load jump gates: %w", err)
	}

	rows, _ = p.Query(ctx,
		`SELECT id, sector_id, kind, name, x, y, radius, richness, common_knowledge
		   FROM map_features ORDER BY id`)
	m.Features, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (f galaxy.Feature, err error) {
		err = row.Scan(&f.ID, &f.SectorID, &f.Kind, &f.Name, &f.X, &f.Y, &f.Radius, &f.Richness, &f.CommonKnowledge)
		return f, err
	})
	if err != nil {
		return galaxy.Map{}, fmt.Errorf("db: load map features: %w", err)
	}
	return m, nil
}
