package game

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeWriter records the writes flushState makes, without a database. gate, when
// non-nil, blocks UpdateObjectState until closed (to prove writes run off-lock).
type fakeWriter struct {
	mu      sync.Mutex
	updates map[uint64][4]int64 // id → [x, y, health, shield]
	deletes map[uint64]bool
	gate    chan struct{}
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{updates: map[uint64][4]int64{}, deletes: map[uint64]bool{}}
}

func (f *fakeWriter) UpdateObjectState(_ context.Context, id uint64, x, y, health, shield int64) error {
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates[id] = [4]int64{x, y, health, shield}
	return nil
}

func (f *fakeWriter) DeleteObject(_ context.Context, id uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes[id] = true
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
	fw.updates = map[uint64][4]int64{}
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
	if got, ok := fw.updates[2]; !ok || got[2] >= round(w.objects[2].maxHealth()) {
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
	fw.gate = make(chan struct{}) // UpdateObjectState blocks until we close this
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
