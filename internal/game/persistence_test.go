package game

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// fakeWriter records the writes flushState makes, without a database. gate, when
// non-nil, blocks SaveObject until closed (to prove writes run off-lock). fail, when
// non-nil, decides which writes fail; id is the object.
type fakeWriter struct {
	mu      sync.Mutex
	updates map[uint64]SavedObject // the last one of each object
	log     []string               // every successful call
	deletes map[uint64]bool
	gate    chan struct{}
	fail    func(id uint64) error
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{updates: map[uint64]SavedObject{}, deletes: map[uint64]bool{}}
}

func (f *fakeWriter) SaveObject(_ context.Context, s SavedObject) error {
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(s.ID); err != nil {
			return err
		}
	}
	f.updates[s.ID] = s
	f.log = append(f.log, fmt.Sprintf("save %d", s.ID))
	return nil
}

func (f *fakeWriter) DeleteObject(_ context.Context, id uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(id); err != nil {
			return err
		}
	}
	f.deletes[id] = true
	f.log = append(f.log, fmt.Sprintf("delete %d", id))
	return nil
}

func (f *fakeWriter) wasUpdated(id uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.updates[id]
	return ok
}

// TestFlushWritesOnlyDirtyPersistentRows verifies the writer flushes only objects
// that changed and own a DB row — clean objects and dev spawns are skipped.
func TestFlushWritesOnlyDirtyPersistentRows(t *testing.T) {
	w := New()
	fw := newFakeWriter()
	w.SetWriter(fw)
	w.Load([]Seed{
		{ID: 1, X: 0, Y: 0, BaseMass: 1000, Modules: skiffModules()}, // will move → dirty
		{ID: 2, X: 0, Y: 0, BaseMass: 1000, Modules: skiffModules()}, // stays put → clean
	})
	devID := w.SpawnFor().ID // dev spawn → not persistent

	w.SetTarget(1, 100000, 0)
	w.SetTarget(devID, 100000, 0)
	w.Tick(time.Second) // object 1 and the dev spawn move; object 2 holds

	w.flushState(context.Background())

	if !fw.wasUpdated(1) {
		t.Fatalf("moved persistent object 1 should have been flushed")
	}
	if fw.wasUpdated(2) {
		t.Fatalf("stationary object 2 should not have been flushed")
	}
	if fw.wasUpdated(devID) {
		t.Fatalf("dev spawn %d has no DB row and must not be flushed", devID)
	}

	// A second flush with no further change writes nothing (dirty flag cleared).
	fw.updates = map[uint64]SavedObject{}
	w.flushState(context.Background())
	if len(fw.updates) != 0 {
		t.Fatalf("re-flush without changes wrote %d rows, want 0", len(fw.updates))
	}
}

// TestFlushPersistsDamageAndDeletesDestroyed verifies a damaged persistent object
// flushes its lowered health, and a destroyed one is deleted from the store.
func TestFlushPersistsDamageAndDeletesDestroyed(t *testing.T) {
	turret := turretModule(t)
	w := New()
	fw := newFakeWriter()
	w.SetWriter(fw)
	w.SetRNG(func() float64 { return 0 }) // always hit

	// Persistent attacker (id 1, turret + ammo) vs persistent soft target (id 2).
	w.Load([]Seed{
		{ID: 1, X: 0, Y: 0, BaseMass: 1000, Modules: []Module{turret},
			Cargo: []Cargo{{Item: "ammunition", UnitMass: 2, Quantity: 100}}},
		{ID: 2, X: 100, Y: 0, BaseMass: 0}, // ~100 hull, 0 shield
	})
	w.SetFire(1, 2)

	// One shot: target damaged but alive.
	w.Tick(100 * time.Millisecond)
	w.flushState(context.Background())
	if got, ok := fw.updates[2]; !ok || got.Health >= round(w.objects[2].maxHealth()) {
		t.Fatalf("target 2 should flush reduced health, got %+v (ok=%v)", got, ok)
	}

	// Sustain fire to destruction.
	for i := 0; i < 2000 && w.Count() == 2; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if _, ok := w.Get(2); ok {
		t.Fatalf("target 2 should be destroyed")
	}
	w.flushState(context.Background())
	if !fw.deletes[2] {
		t.Fatalf("destroyed persistent object 2 should be deleted from the store")
	}
}

// TestFlushDoesNotBlockTick proves the DB write runs off the lock: while a flush
// is blocked inside the writer, the tick loop still advances.
func TestFlushDoesNotBlockTick(t *testing.T) {
	w := New()
	fw := newFakeWriter()
	fw.gate = make(chan struct{}) // SaveObject blocks until we close this
	w.SetWriter(fw)
	w.Load([]Seed{{ID: 1, X: 0, Y: 0, BaseMass: 1000, Modules: skiffModules()}})
	w.SetTarget(1, 100000, 0)
	w.Tick(time.Second) // object 1 moves → dirty

	flushDone := make(chan struct{})
	go func() { w.flushState(context.Background()); close(flushDone) }()
	time.Sleep(30 * time.Millisecond) // let flush snapshot (under lock) then block on the write

	tickDone := make(chan struct{})
	go func() { w.Tick(time.Millisecond); close(tickDone) }()
	select {
	case <-tickDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Tick blocked while the writer was flushing — the lock is held during I/O")
	}

	close(fw.gate) // release the blocked write
	<-flushDone
}

// savedShip loads a ship from the database, as far as the world can tell.
func savedShip(t *testing.T, w *World, id uint64) *Object {
	t.Helper()
	o := warship("skiff", []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion", "armour_plates_common_n", "turret_basic", "sensor_basic"})
	w.Load([]Seed{{ID: id, TypeKey: "skiff", BaseMass: o.baseMass, Slots: o.slots, CargoCapacity: o.cargoCapacity,
		Modules: o.modules, Cargo: o.cargo}})
	return w.objects[id]
}

// TestFlushSavesOnlyWhatChanged: hold and fitting are written when they changed, together
// with everything else and in one call.
func TestFlushSavesOnlyWhatChanged(t *testing.T) {
	w, fw := New(), newFakeWriter()
	w.SetWriter(fw)
	w.SetRNG(func() float64 { return 0 })
	o := savedShip(t, w, 1)
	flush := func() SavedObject {
		t.Helper()
		delete(fw.updates, 1)
		w.flushState(context.Background())
		return fw.updates[1]
	}
	if s := flush(); s.ID != 0 {
		t.Fatalf("saved without a change: %+v", s)
	}
	w.SetTarget(1, 1000, 0)
	w.Tick(time.Second)
	if s := flush(); s.X == 0 || s.Cargo != nil || s.Modules != nil {
		t.Fatalf("after moving: %+v", s)
	}
	w.objects[2] = dummy(2, 100, 0)
	w.Stop(1)
	w.SetFire(1, 2)
	w.Tick(time.Second)
	w.CeaseFire(1)
	want := []SavedCargo{{Key: "ammunition", Quantity: 179}}
	if s := flush(); s.Cargo == nil || !reflect.DeepEqual(*s.Cargo, want) || s.Modules != nil {
		t.Fatalf("after a shot: %+v", s)
	}
	w.SwitchModule(1, "external", 1, false)
	s := flush()
	if s.Modules == nil || len(*s.Modules) != 6 || !(*s.Modules)[5].Off || (*s.Modules)[4].Off {
		t.Fatalf("after switching: %+v", s)
	}
	o.armour = 77
	o.dirty = true
	if s := flush(); s.Armour != 77 || s.Modules != nil || s.Cargo != nil {
		t.Fatalf("after damage: %+v", s)
	}
	// Spare modules are saved with the hold.
	o.cargo = append(o.cargo, spareModule(mustModule("laser_common_n"), 2))
	o.cargoChanged()
	if s := flush(); s.Cargo == nil || !reflect.DeepEqual((*s.Cargo)[1], SavedCargo{Key: "laser_common_n", Spare: true, Quantity: 2}) {
		t.Fatalf("spare modules: %+v", s)
	}
}

// TestFailedWriteIsRetried: nothing is lost if the database is away for a while, not even
// what happens meanwhile, and one bad object does not stop the others.
func TestFailedWriteIsRetried(t *testing.T) {
	w, fw := New(), newFakeWriter()
	w.SetWriter(fw)
	savedShip(t, w, 1)
	savedShip(t, w, 2)
	fw.fail = func(id uint64) error {
		if id == 1 {
			return errors.New("no database")
		}
		return nil
	}
	w.SwitchModule(1, "external", 1, false)
	w.SwitchModule(2, "external", 1, false)
	w.flushState(context.Background())
	if fw.wasUpdated(1) || !fw.wasUpdated(2) {
		t.Fatalf("got %v", fw.log)
	}
	w.SwitchModule(1, "external", 0, false)
	w.flushState(context.Background())
	fw.fail = nil
	w.flushState(context.Background())
	s := fw.updates[1]
	if s.Modules == nil || !(*s.Modules)[4].Off || !(*s.Modules)[5].Off || s.Cargo == nil {
		t.Fatalf("after two failures: %+v", s)
	}
	fw.log = nil
	if w.flushState(context.Background()); len(fw.log) != 0 {
		t.Fatalf("saved again: %v", fw.log)
	}
}

// TestDestroyedObjectStaysGone: a failed delete is retried too, and no write follows it.
func TestDestroyedObjectStaysGone(t *testing.T) {
	w, fw := New(), newFakeWriter()
	w.SetWriter(fw)
	w.SetRNG(func() float64 { return 0 })
	o := savedShip(t, w, 1)
	w.objects[2] = warship("skiff", []string{"turret_basic", "solar_panel_common_n"})
	w.objects[2].ID = 2
	o.health, o.shield, o.armour = 1, 0, 0
	o.dirty = true
	w.SetFire(2, 1)
	fw.fail = func(uint64) error { return errors.New("no database") }

	// It dies while a write of it is under way.
	fw.gate = make(chan struct{})
	done := make(chan struct{})
	go func() { w.flushState(context.Background()); close(done) }()
	time.Sleep(20 * time.Millisecond)
	w.Tick(100 * time.Millisecond)
	close(fw.gate)
	<-done
	if w.Count() != 1 {
		t.Fatalf("still there")
	}
	fw.fail = nil
	for range 3 {
		w.flushState(context.Background())
	}
	if want := []string{"delete 1"}; !reflect.DeepEqual(fw.log, want) {
		t.Fatalf("want %v, got %v", want, fw.log)
	}
}

// TestRowDeletedByOthers: an object the seed has replaced is not written any more.
func TestRowDeletedByOthers(t *testing.T) {
	w, fw := New(), newFakeWriter()
	w.SetWriter(fw)
	savedShip(t, w, 1)
	calls := 0
	fw.fail = func(uint64) error { calls++; return fmt.Errorf("wrapped: %w", ErrObjectGone) }
	for on := range 6 {
		w.SwitchModule(1, "external", 1, on%2 == 1)
		w.flushState(context.Background())
	}
	if calls != 1 || w.Count() != 1 {
		t.Fatalf("%d writes, %d objects", calls, w.Count())
	}
}

// TestRunSavesBeforeItReturns: a change made just before the shutdown is not lost.
func TestRunSavesBeforeItReturns(t *testing.T) {
	w, fw := New(), newFakeWriter()
	w.SetWriter(fw)
	o := savedShip(t, w, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	w.mu.Lock()
	o.cargo[0].Quantity = 5
	o.cargoChanged()
	w.mu.Unlock()
	cancel()
	<-done
	if s := fw.updates[1]; s.Cargo == nil || (*s.Cargo)[0].Quantity != 5 {
		t.Fatalf("got %+v", s)
	}
}
