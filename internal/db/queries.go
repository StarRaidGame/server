package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"
)

// ErrNotFound is returned by the lookups below when no row matches. Callers
// translate it into a domain decision (e.g. invalid credentials) — it must not
// leak which of several inputs was wrong.
var ErrNotFound = errors.New("db: not found")

// Pool is the server's PostgreSQL connection pool plus the query methods the
// session/auth layers need. PostgreSQL is the single source of truth; this is
// the read path that loads the active slice into memory (see docs/database.md).
type Pool struct {
	*pgxpool.Pool
}

// Open creates a connection pool for dsn and verifies connectivity.
func Open(ctx context.Context, dsn string) (*Pool, error) {
	p, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("db: new pool: %w", err)
	}
	if err := p.Ping(ctx); err != nil {
		p.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	return &Pool{p}, nil
}

// Account is the credential row used for login.
type Account struct {
	ID           int64
	PasswordHash string
	Status       string
}

// AccountByEmail looks up an account by its email (the wire "username").
func (p *Pool) AccountByEmail(ctx context.Context, email string) (Account, error) {
	var a Account
	err := p.QueryRow(ctx,
		`SELECT id, password_hash, status FROM accounts WHERE email = $1`, email,
	).Scan(&a.ID, &a.PasswordHash, &a.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, fmt.Errorf("db: account by email: %w", err)
	}
	return a, nil
}

// ControlledObjectForAccount resolves the object a player controls: the account's
// character's object (login → character → object). Returns ErrNotFound if the
// account has no character/object yet.
func (p *Pool) ControlledObjectForAccount(ctx context.Context, accountID int64) (uint64, error) {
	var id int64
	err := p.QueryRow(ctx,
		`SELECT o.id FROM objects o
		   JOIN characters c ON o.owner_character_id = c.id
		  WHERE c.account_id = $1
		  ORDER BY o.id
		  LIMIT 1`, accountID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("db: controlled object for account: %w", err)
	}
	return uint64(id), nil
}

// UpdateAccountLastLogin stamps the account's last_login_at. Best-effort.
func (p *Pool) UpdateAccountLastLogin(ctx context.Context, accountID int64) error {
	_, err := p.Exec(ctx, `UPDATE accounts SET last_login_at = now() WHERE id = $1`, accountID)
	return err
}

// SectorObject is an object loaded for an active sector, fat: its class base
// attributes plus its per-instance fitting (modules + cargo). The server derives
// the object's live attributes (mass/power/speed/shield) from this (see
// docs/objects.md); the catalog gives structure, the fitting gives configuration.
type SectorObject struct {
	ID       uint64
	X, Y     int64
	Name     string // objects.name ("" when NULL) — titles the info/scan panel
	TypeKey  string // object_class.key — carried on the beacon for client sprites
	BaseMass int64  // object_class.base_mass
	// Slots and CargoVolume are the class's slot capacity and hold volume.
	Slots       []catalog.Slot
	CargoVolume int64
	Health      *int64 // persisted hull; NULL until combat write-back stamps it
	Shield      *int64 // persisted shield; NULL → server stamps full from derived caps
	Armour      *int64 // persisted armour; NULL → undamaged
	Modules     []SectorModule
	Cargo       []SectorCargo
}

// SectorModule is one installed module on a loaded object: what it is, the slot it
// sits in, its mass and the behaviour parameters the server's derivation reads.
type SectorModule struct {
	Key       string // module_types.key
	Name      string
	SizeClass string
	SlotKind  string // object_modules.slot_kind — where it is fitted
	SlotIndex int
	Mass      int64
	Params    catalog.ModuleParams
	Tier      catalog.Tier
	Off       bool // switched off by the player (object_modules.status)
}

// SectorCargo is one cargo stack on a loaded object: item key and name, per-unit
// mass and volume, quantity. The item key lets the server find ammunition to
// consume in combat. A spare module is a stack of category "module" with its module
// key as the item.
type SectorCargo struct {
	Item       string
	Name       string
	Category   string
	Tier       catalog.Tier // of a spare module
	UnitMass   int64
	UnitVolume int64
	Quantity   int64
}

// FirstSectorID returns the id of the lowest-numbered sector (the starting area
// for now), and ok=false if no sector exists yet (DB not seeded).
func (p *Pool) FirstSectorID(ctx context.Context) (id int64, ok bool, err error) {
	err = p.QueryRow(ctx, `SELECT id FROM sectors ORDER BY id LIMIT 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("db: first sector: %w", err)
	}
	return id, true, nil
}

// LoadSectorObjects returns every object in the given sector (the naive active
// set for now; sector/interest scoping is refined in later slices), each loaded
// fat: class base attributes joined from object_class, plus the per-instance
// fitting (object_modules joined to module_types, object_items joined to
// item_types). Three queries keyed by object_id rather than one wide join, so an
// object's modules and cargo don't multiply each other.
func (p *Pool) LoadSectorObjects(ctx context.Context, sectorID int64) ([]SectorObject, error) {
	rows, err := p.Query(ctx,
		`SELECT o.id, o.x, o.y, COALESCE(o.name, ''), oc.key, oc.base_mass,
		        oc.slots, oc.base_cargo_volume, o.health, o.shield, o.armour
		   FROM objects o JOIN object_class oc ON o.object_class_id = oc.id
		  WHERE o.sector_id = $1 ORDER BY o.id`, sectorID)
	if err != nil {
		return nil, fmt.Errorf("db: load sector objects: %w", err)
	}
	defer rows.Close()

	out := make([]SectorObject, 0)
	byID := make(map[uint64]*SectorObject)
	for rows.Next() {
		var o SectorObject
		var id int64
		var slots []byte
		// health/shield/armour are nullable INT — scanned into **int64 so NULL → nil.
		if err := rows.Scan(&id, &o.X, &o.Y, &o.Name, &o.TypeKey, &o.BaseMass,
			&slots, &o.CargoVolume, &o.Health, &o.Shield, &o.Armour); err != nil {
			return nil, fmt.Errorf("db: scan object: %w", err)
		}
		if err := json.Unmarshal(slots, &o.Slots); err != nil {
			return nil, fmt.Errorf("db: class slots for object %d: %w", id, err)
		}
		o.ID = uint64(id)
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: load sector objects: %w", err)
	}
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	if err := p.loadSectorModules(ctx, sectorID, byID); err != nil {
		return nil, err
	}
	if err := p.loadSectorCargo(ctx, sectorID, byID); err != nil {
		return nil, err
	}
	return out, nil
}

// loadSectorModules attaches each object's installed modules to the matching
// SectorObject, by slot (players see weapons in this order).
func (p *Pool) loadSectorModules(ctx context.Context, sectorID int64, byID map[uint64]*SectorObject) error {
	rows, err := p.Query(ctx,
		`SELECT om.object_id, mt.key, mt.name, mt.size_class, om.slot_kind, om.slot_index, mt.mass, mt.params, mt.tier, om.status
		   FROM object_modules om
		   JOIN module_types mt ON om.module_type_id = mt.id
		   JOIN objects o ON om.object_id = o.id
		  WHERE o.sector_id = $1 ORDER BY om.object_id, om.slot_kind DESC, om.slot_index`, sectorID)
	if err != nil {
		return fmt.Errorf("db: load sector modules: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var objID int64
		var m SectorModule
		var params []byte
		var tier, status string
		if err := rows.Scan(&objID, &m.Key, &m.Name, &m.SizeClass, &m.SlotKind, &m.SlotIndex, &m.Mass, &params, &tier, &status); err != nil {
			return fmt.Errorf("db: scan module: %w", err)
		}
		if err := json.Unmarshal(params, &m.Params); err != nil {
			return fmt.Errorf("db: module params for object %d: %w", objID, err)
		}
		m.Tier, m.Off = catalog.TierByName(tier), status == statusOff
		if o := byID[uint64(objID)]; o != nil {
			o.Modules = append(o.Modules, m)
		}
	}
	return rows.Err()
}

// Values of object_modules.status.
const (
	statusOn  = "active"
	statusOff = "off"
)

// SaveObject writes an object's server-authoritative live state back to its row
// (position + condition) and, where they changed, its hold and fitting: all of it or
// nothing. Satisfies game.StateWriter; called off the tick loop by the world's writer
// goroutine. Only the clearly server-owned fields are written — the server-vs-admin
// field-authority reconciliation is a TBD (docs/database.md "Consistency concern").
//
// The row is locked by its UPDATE first. If the admin seed deletes it at the same time,
// either this waits and finds it gone, or the seed waits and then deletes everything
// written here as well.
func (p *Pool) SaveObject(ctx context.Context, s game.SavedObject) error {
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE objects SET x = $2, y = $3, health = $4, shield = $5, armour = $6, updated_at = now() WHERE id = $1`,
			int64(s.ID), s.X, s.Y, s.Health, s.Shield, s.Armour)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return game.ErrObjectGone
		}
		if s.Modules != nil {
			if err := saveModules(ctx, tx, int64(s.ID), *s.Modules); err != nil {
				return fmt.Errorf("modules: %w", err)
			}
		}
		if s.Cargo != nil {
			if err := saveCargo(ctx, tx, int64(s.ID), *s.Cargo); err != nil {
				return fmt.Errorf("cargo: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db: save object %d: %w", s.ID, err)
	}
	return nil
}

// saveModules replaces the fitting. The row of a module that stays in its slot is kept,
// and with it what this server knows nothing about, such as its quality.
func saveModules(ctx context.Context, tx pgx.Tx, objectID int64, modules []game.SavedModule) error {
	var keys, kinds, statuses []string
	var indexes []int32
	for _, m := range modules {
		status := statusOn
		if m.Off {
			status = statusOff
		}
		keys, kinds, statuses = append(keys, m.Key), append(kinds, m.SlotKind), append(statuses, status)
		indexes = append(indexes, int32(m.SlotIndex))
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM object_modules om WHERE object_id = $1 AND NOT EXISTS (
		   SELECT 1 FROM unnest($2::text[], $3::text[], $4::int[]) AS want(key, kind, idx)
		     JOIN module_types mt ON mt.key = want.key
		    WHERE mt.id = om.module_type_id AND want.kind = om.slot_kind AND want.idx = om.slot_index)`,
		objectID, keys, kinds, indexes); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx,
		`INSERT INTO object_modules (object_id, module_type_id, slot_kind, slot_index, status)
		 SELECT $1, mt.id, want.kind, want.idx, want.status
		   FROM unnest($2::text[], $3::text[], $4::int[], $5::text[]) AS want(key, kind, idx, status)
		   JOIN module_types mt ON mt.key = want.key
		 ON CONFLICT (object_id, slot_kind, slot_index) DO UPDATE SET status = excluded.status`,
		objectID, keys, kinds, indexes, statuses)
	return allWritten(tag.RowsAffected(), len(modules), err)
}

// saveCargo replaces the content of the hold, items and spare modules.
func saveCargo(ctx context.Context, tx pgx.Tx, objectID int64, cargo []game.SavedCargo) error {
	for _, part := range []struct {
		spare            bool
		table, ref, from string
	}{
		{false, "object_items", "item_type_id", "item_types"},
		{true, "object_stored_modules", "module_type_id", "module_types"},
	} {
		var keys []string
		var quantities []int64
		for _, c := range cargo {
			if c.Spare == part.spare {
				keys, quantities = append(keys, c.Key), append(quantities, c.Quantity)
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+part.table+` WHERE object_id = $1`, objectID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`INSERT INTO `+part.table+` (object_id, `+part.ref+`, quantity)
			 SELECT $1, t.id, want.quantity
			   FROM unnest($2::text[], $3::bigint[]) WITH ORDINALITY AS want(key, quantity, position)
			   JOIN `+part.from+` t ON t.key = want.key
			  ORDER BY want.position`, objectID, keys, quantities)
		if err := allWritten(tag.RowsAffected(), len(keys), err); err != nil {
			return fmt.Errorf("%s: %w", part.table, err)
		}
	}
	return nil
}

// allWritten turns a key missing in the catalog into an error. The join would otherwise
// drop that part of the ship without a word.
func allWritten(rows int64, want int, err error) error {
	if err == nil && rows != int64(want) {
		err = fmt.Errorf("%d of %d rows written, a key is not in the catalog", rows, want)
	}
	return err
}

// DeleteObject removes a destroyed object's row (cascading to its modules/cargo —
// its cargo ceases to exist, items.md). DECISION (placeholder): a hard DELETE
// keeps the active set clean; the alternative — status='destroyed' to retain
// wreck history — is a small open decision (LoadSectorObjects would then filter
// on status). Satisfies game.StateWriter.
func (p *Pool) DeleteObject(ctx context.Context, id uint64) error {
	_, err := p.Exec(ctx, `DELETE FROM objects WHERE id = $1`, int64(id))
	if err != nil {
		return fmt.Errorf("db: delete object %d: %w", id, err)
	}
	return nil
}

// loadSectorCargo attaches each object's cargo stacks to the matching SectorObject,
// in a stable order (players see it).
func (p *Pool) loadSectorCargo(ctx context.Context, sectorID int64, byID map[uint64]*SectorObject) error {
	rows, err := p.Query(ctx,
		`SELECT object_id, key, name, category, tier, mass, volume, quantity FROM (
		   SELECT oi.object_id, it.key, it.name, it.category, '' AS tier, it.mass, it.volume, oi.quantity, 0 AS part, oi.id
		     FROM object_items oi
		     JOIN item_types it ON oi.item_type_id = it.id
		   UNION ALL
		   SELECT os.object_id, mt.key, mt.name, 'module', mt.tier, mt.mass, mt.volume, os.quantity, 1, os.id
		     FROM object_stored_modules os
		     JOIN module_types mt ON os.module_type_id = mt.id
		 ) AS hold
		  WHERE object_id IN (SELECT id FROM objects WHERE sector_id = $1)
		  ORDER BY object_id, part, id`, sectorID)
	if err != nil {
		return fmt.Errorf("db: load sector cargo: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var objID int64
		var c SectorCargo
		var tier string
		if err := rows.Scan(&objID, &c.Item, &c.Name, &c.Category, &tier, &c.UnitMass, &c.UnitVolume, &c.Quantity); err != nil {
			return fmt.Errorf("db: scan cargo: %w", err)
		}
		c.Tier = catalog.TierByName(tier)
		if o := byID[uint64(objID)]; o != nil {
			o.Cargo = append(o.Cargo, c)
		}
	}
	return rows.Err()
}
