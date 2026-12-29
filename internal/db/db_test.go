package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"
)

// newDatabase creates an empty database next to the one STARRAID_TEST_DATABASE_URL names,
// which has to be a throwaway server. DATABASE_URL is deliberately not used.
func newDatabase(t *testing.T) (dsn string) {
	t.Helper()
	server := os.Getenv("STARRAID_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("STARRAID_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, server)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	name := fmt.Sprintf("test_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		pool.Close()
	})
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// TestFittingMigration goes from 00004 with data to 00005 and back, twice. Two modules in
// one slot, which nothing prevented before, must not stop it.
func TestFittingMigration(t *testing.T) {
	dsn := newDatabase(t)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	goose.SetBaseFS(migrationFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string) {
		t.Helper()
		if _, err := conn.Exec(query); err != nil {
			t.Fatalf("%v in %s", err, query)
		}
	}
	must(goose.UpTo(conn, "migrations", 4))
	exec(`INSERT INTO object_class (key, name, kind, size_class, base_mass, base_cargo_volume) VALUES ('skiff', 'Skiff', 'ship', 'S', 1000, 50)`)
	exec(`INSERT INTO module_types (key, name, slot_kind, size_class, mass) VALUES ('a', 'A', 'internal', 'N', 1), ('b', 'B', 'internal', 'N', 1), ('c', 'C', 'external', 'N', 1)`)
	exec(`INSERT INTO sectors (name) VALUES ('x')`)
	exec(`INSERT INTO objects (object_class_id, sector_id, health) SELECT oc.id, s.id, 7 FROM object_class oc, sectors s, generate_series(1, 2)`)
	exec(`INSERT INTO object_modules (object_id, module_type_id, slot_kind, slot_index)
	      SELECT o.id, m.id, m.slot_kind, v.idx FROM (SELECT min(id) AS id FROM objects) o,
	             (VALUES (1, 'a', 0), (2, 'b', 0), (3, 'a', 2), (4, 'b', 2), (5, 'b', 2), (6, 'c', 0)) v(n, key, idx)
	        JOIN module_types m ON m.key = v.key ORDER BY v.n`)
	slots := func() (out []string) {
		t.Helper()
		rows, err := conn.Query(`SELECT mt.key || om.slot_index FROM object_modules om JOIN module_types mt ON mt.id = om.module_type_id ORDER BY om.id`)
		must(err)
		defer rows.Close()
		for rows.Next() {
			var s string
			must(rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}
	want := []string{"a0", "b3", "a2", "b4", "b5", "c0"}
	for round := range 2 {
		must(goose.Up(conn, "migrations"))
		if got := slots(); !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: want %v, got %v", round, want, got)
		}
		if _, err := conn.Exec(`UPDATE object_modules SET slot_index = 0 WHERE slot_kind = 'internal'`); err == nil {
			t.Fatalf("two modules in one slot are still possible")
		}
		exec(`UPDATE objects SET armour = 5`)
		exec(`INSERT INTO object_stored_modules (object_id, module_type_id, quantity) SELECT max(o.id), min(m.id), 3 FROM objects o, module_types m`)
		must(goose.DownTo(conn, "migrations", 4))
		if got := slots(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after going back: %v", got)
		}
	}
	must(goose.Up(conn, "migrations"))
	pool, err := Open(context.Background(), dsn)
	must(err)
	defer pool.Close()
	must(catalog.Sync(context.Background(), pool.Pool))
	must(catalog.Sync(context.Background(), pool.Pool))
	var n int
	must(conn.QueryRow(`SELECT count(*) FROM module_types WHERE tier = 'rare' AND volume > 0 AND module_group <> '' AND family <> '' AND description <> ''`).Scan(&n))
	if n < 30 {
		t.Errorf("only %d rare modules after the sync", n)
	}
}

// fleet is a database with n skiffs in one sector.
func fleet(t *testing.T, n int) (*Pool, int64, []uint64) {
	t.Helper()
	dsn := newDatabase(t)
	goose.SetLogger(goose.NopLogger())
	if err := Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := catalog.Sync(ctx, pool.Pool); err != nil {
		t.Fatal(err)
	}
	var sector int64
	if err := pool.QueryRow(ctx, `INSERT INTO sectors (name) VALUES ('x') RETURNING id`).Scan(&sector); err != nil {
		t.Fatal(err)
	}
	var ids []uint64
	for range n {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO objects (object_class_id, sector_id) SELECT id, $1 FROM object_class WHERE key = 'skiff' RETURNING id`, sector).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, uint64(id))
	}
	return pool, sector, ids
}

func modulesOf(m ...game.SavedModule) *[]game.SavedModule { return &m }
func cargoOf(c ...game.SavedCargo) *[]game.SavedCargo     { return &c }

func TestSaveObject(t *testing.T) {
	pool, sector, ids := fleet(t, 2)
	ctx := context.Background()
	load := func() SectorObject {
		t.Helper()
		objs, err := pool.LoadSectorObjects(ctx, sector)
		if err != nil {
			t.Fatal(err)
		}
		if other := objs[1]; other.Health != nil || len(other.Modules)+len(other.Cargo) != 0 {
			t.Fatalf("the other ship changed: %+v", other)
		}
		return objs[0]
	}
	state := game.SavedObject{ID: ids[0], X: 1, Y: 2, Health: 3, Shield: 4, Armour: 5}
	first := state
	first.Modules = modulesOf(game.SavedModule{Key: "turret_basic", SlotKind: "external"},
		game.SavedModule{Key: "gen_hydrogen_basic", SlotKind: "internal", SlotIndex: 2},
		game.SavedModule{Key: "shield_basic", SlotKind: "internal", SlotIndex: 0, Off: true})
	first.Cargo = cargoOf(game.SavedCargo{Key: "ammunition", Quantity: 1 << 40}, game.SavedCargo{Key: "laser_rare_n", Spare: true, Quantity: 2},
		game.SavedCargo{Key: "hydrogen", Quantity: 7})
	if err := pool.SaveObject(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE object_modules SET quality = 55`); err != nil {
		t.Fatal(err)
	}
	summary := func(o SectorObject) (out []string) {
		out = append(out, fmt.Sprint(o.X, o.Y, *o.Health, *o.Shield, *o.Armour))
		for _, m := range o.Modules {
			out = append(out, fmt.Sprint(m.Key, " ", m.SlotKind, m.SlotIndex, " off=", m.Off, " tier=", m.Tier))
		}
		for _, c := range o.Cargo {
			out = append(out, fmt.Sprint(c.Item, " ", c.Category, c.Quantity, " tier=", c.Tier))
		}
		return out
	}
	want := []string{"1 2 3 4 5",
		"shield_basic internal0 off=true tier=common", "gen_hydrogen_basic internal2 off=false tier=common", "turret_basic external0 off=false tier=common",
		"ammunition ammunition1099511627776 tier=", "hydrogen fuel7 tier=", "laser_rare_n module2 tier=rare"}
	if got := summary(load()); !reflect.DeepEqual(got, want) {
		t.Fatalf("want %q\ngot  %q", want, got)
	}

	// Only the state: hold and fitting stay.
	state.X = 9
	if err := pool.SaveObject(ctx, state); err != nil {
		t.Fatal(err)
	}
	want[0] = "9 2 3 4 5"
	if got := summary(load()); !reflect.DeepEqual(got, want) {
		t.Fatalf("want %q\ngot  %q", want, got)
	}

	// A refit: one module stays, one is replaced in its slot, one goes; the hold empties.
	refit := state
	refit.Modules = modulesOf(game.SavedModule{Key: "gen_hydrogen_basic", SlotKind: "internal", SlotIndex: 2, Off: true},
		game.SavedModule{Key: "laser_common_n", SlotKind: "external"})
	refit.Cargo = cargoOf()
	if err := pool.SaveObject(ctx, refit); err != nil {
		t.Fatal(err)
	}
	want = []string{"9 2 3 4 5", "gen_hydrogen_basic internal2 off=true tier=common", "laser_common_n external0 off=false tier=common"}
	if got := summary(load()); !reflect.DeepEqual(got, want) {
		t.Fatalf("want %q\ngot  %q", want, got)
	}
	var kept, fresh int
	if err := pool.QueryRow(ctx, `SELECT max(quality) FILTER (WHERE slot_kind = 'internal'), max(quality) FILTER (WHERE slot_kind = 'external') FROM object_modules`).Scan(&kept, &fresh); err != nil {
		t.Fatal(err)
	}
	if kept != 55 || fresh != 100 {
		t.Errorf("quality of the module that stayed %d, of the new one %d", kept, fresh)
	}

	// All or nothing: the last step fails on an unknown key.
	broken := state
	broken.X, broken.Modules = 77, modulesOf()
	broken.Cargo = cargoOf(game.SavedCargo{Key: "hydrogen", Quantity: 1}, game.SavedCargo{Key: "no_such_module", Spare: true, Quantity: 1})
	if err := pool.SaveObject(ctx, broken); err == nil {
		t.Errorf("an unknown key was accepted")
	}
	if got := summary(load()); !reflect.DeepEqual(got, want) {
		t.Fatalf("half saved: want %q\ngot  %q", want, got)
	}

	if err := pool.SaveObject(ctx, game.SavedObject{ID: 1 << 40, Modules: refit.Modules}); !errors.Is(err, game.ErrObjectGone) {
		t.Errorf("unknown object: %v", err)
	}
}

// TestSaveWhileTheSeedRuns: the admin seed deletes the objects while the server saves
// them. Neither may fail, and nothing of them may be left.
func TestSaveWhileTheSeedRuns(t *testing.T) {
	pool, _, ids := fleet(t, 40)
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				err := pool.SaveObject(ctx, game.SavedObject{ID: id, X: int64(i),
					Modules: modulesOf(game.SavedModule{Key: []string{"laser_common_n", "turret_basic"}[i%2], SlotKind: "external"}),
					Cargo:   cargoOf(game.SavedCargo{Key: "shield_basic", Spare: true, Quantity: 1})})
				if errors.Is(err, game.ErrObjectGone) {
					return
				}
				if err != nil {
					t.Errorf("save: %v", err)
				}
			}
			t.Errorf("object %d was never deleted", id)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := pool.Exec(ctx, `DELETE FROM objects`); err != nil {
		t.Errorf("seed: %v", err)
	}
	wg.Wait()
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM objects) + (SELECT count(*) FROM object_modules) + (SELECT count(*) FROM object_stored_modules)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows left, err %v", left, err)
	}
}
