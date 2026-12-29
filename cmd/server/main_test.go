package main

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/db"
	"github.com/xuedi/starraid-server/internal/game"
)

// TestShipFromDatabase follows a ship from its rows to the readout its owner gets.
// It writes to the database, so it runs only when STARRAID_TEST_DATABASE_URL names a
// throwaway one; DATABASE_URL is deliberately not used.
func TestShipFromDatabase(t *testing.T) {
	dsn := os.Getenv("STARRAID_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("STARRAID_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	if err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer pool.Close()
	if err := catalog.Sync(ctx, pool.Pool); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var sectorID, objectID int64
	if err := pool.QueryRow(ctx, `INSERT INTO sectors (name) VALUES ('ship test') RETURNING id`).Scan(&sectorID); err != nil {
		t.Fatalf("insert sector: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM objects WHERE sector_id = $1`, sectorID)
		_, _ = pool.Exec(ctx, `DELETE FROM sectors WHERE id = $1`, sectorID)
	}()
	if err := pool.QueryRow(ctx,
		`INSERT INTO objects (object_class_id, sector_id, name)
		 SELECT id, $1, 'Tester' FROM object_class WHERE key = 'corvette' RETURNING id`, sectorID).Scan(&objectID); err != nil {
		t.Fatalf("insert object: %v", err)
	}
	// Two thrusters on one generator draw too much. Sensors are cut first, but that is
	// not enough.
	for _, m := range []struct {
		key, kind string
		index     int
	}{
		{"sensor_basic", "external", 1}, {"thruster_ion", "internal", 3}, {"thruster_ion", "internal", 2},
		{"shield_basic", "internal", 1}, {"gen_hydrogen_basic", "internal", 0},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO object_modules (object_id, module_type_id, slot_kind, slot_index)
			 SELECT $1, id, $3, $4 FROM module_types WHERE key = $2`, objectID, m.key, m.kind, m.index); err != nil {
			t.Fatalf("insert module: %v", err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO object_items (object_id, item_type_id, quantity)
		 SELECT $1, id, 10 FROM item_types WHERE key = 'ice'`, objectID); err != nil {
		t.Fatalf("insert cargo: %v", err)
	}

	objs, err := pool.LoadSectorObjects(ctx, sectorID)
	if err != nil || len(objs) != 1 {
		t.Fatalf("load: %d objects, err %v", len(objs), err)
	}
	w := game.New()
	w.Load([]game.Seed{worldSeed(objs[0])})
	info, _, ok := w.InfoSince(uint64(objectID), 0)
	if !ok {
		t.Fatalf("no info")
	}

	type fitted struct {
		key, name, kind string
		index           int
		running         bool
	}
	var got []fitted
	for _, m := range info.Modules {
		got = append(got, fitted{m.Key, m.Name, m.SlotKind, m.SlotIndex, m.Running})
	}
	want := []fitted{
		{"gen_hydrogen_basic", "Hydrogen Generator", "internal", 0, true},
		{"shield_basic", "Shield Generator", "internal", 1, true},
		{"thruster_ion", "Ion Thruster", "internal", 2, false},
		{"thruster_ion", "Ion Thruster", "internal", 3, false},
		{"sensor_basic", "Sensor Array", "external", 1, false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("modules:\nwant %+v\ngot  %+v", want, got)
	}
	if want := []game.SlotInfo{{Kind: "internal", SizeClass: "N", Count: 4}, {Kind: "external", SizeClass: "N", Count: 2}}; !reflect.DeepEqual(info.Slots, want) {
		t.Errorf("slots: want %+v, got %+v", want, info.Slots)
	}
	if want := []game.CargoInfo{{Item: "ice", Name: "Ice", Quantity: 10, UnitMass: 3, UnitVolume: 3, Category: "resource"}}; !reflect.DeepEqual(info.Cargo, want) {
		t.Errorf("cargo: want %+v, got %+v", want, info.Cargo)
	}
	if info.CargoUsedVolume != 30 || info.CargoCapacityVolume != 200 {
		t.Errorf("hold: want 30 of 200, got %d of %d", info.CargoUsedVolume, info.CargoCapacityVolume)
	}

	// The world saves the ship, and it comes back the same: switches, spare modules,
	// ammunition and condition.
	w = game.New()
	w.SetWriter(pool)
	w.Load([]game.Seed{worldSeed(objs[0]), {ID: 1 << 60, X: 500, TypeKey: "station", BaseMass: 200000}})
	fitting := []game.WantedModule{
		{SlotKind: "internal", SlotIndex: 0, Key: "hydrogen_generator_rare_n"},
		{SlotKind: "internal", SlotIndex: 1, Key: "shield_basic", Off: true},
		{SlotKind: "internal", SlotIndex: 3, Key: "armour_plates_common_n"},
		{SlotKind: "external", SlotIndex: 0, Key: "laser_common_n"},
		{SlotKind: "external", SlotIndex: 1, Key: "sensor_basic"},
	}
	if out, _ := w.ApplyFitting(uint64(objectID), fitting, []game.StoredModule{{Key: "battery_common_n", Quantity: 2}}, false); !out.Applied {
		t.Fatalf("refit: %+v", out.Problems)
	}
	running, stop := context.WithCancel(ctx)
	stop() // Run saves once more before it returns
	w.Run(running)
	saved, _, _ := w.InfoSince(uint64(objectID), 0)

	if objs, err = pool.LoadSectorObjects(ctx, sectorID); err != nil {
		t.Fatalf("load again: %v", err)
	}
	if o := objs[0]; o.Armour == nil || *o.Armour != 500 || *o.Shield != 0 {
		t.Errorf("condition: %+v", o)
	}
	again := game.New()
	again.Load([]game.Seed{worldSeed(objs[0])})
	if loaded, _, _ := again.InfoSince(uint64(objectID), 0); !reflect.DeepEqual(saved, loaded) {
		t.Errorf("after a restart:\nwant %+v\ngot  %+v", saved, loaded)
	}
}
