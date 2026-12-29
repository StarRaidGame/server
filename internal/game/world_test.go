package game

import (
	"math"
	"sync"
	"testing"
	"time"
)

func TestSpawnGetDespawn(t *testing.T) {
	w := New()
	if w.Count() != 0 {
		t.Fatalf("new world: want 0 objects, got %d", w.Count())
	}

	obj := w.SpawnFor()
	if obj.ID == 0 {
		t.Fatalf("SpawnFor: want a non-zero id")
	}
	if w.Count() != 1 {
		t.Fatalf("after spawn: want 1 object, got %d", w.Count())
	}

	got, ok := w.Get(obj.ID)
	if !ok {
		t.Fatalf("Get(%d): not found after spawn", obj.ID)
	}
	if got != obj {
		t.Fatalf("Get returned %+v, want %+v", got, obj)
	}

	w.Despawn(obj.ID)
	if _, ok := w.Get(obj.ID); ok {
		t.Fatalf("Get(%d): still present after despawn", obj.ID)
	}
	if w.Count() != 0 {
		t.Fatalf("after despawn: want 0 objects, got %d", w.Count())
	}
	w.Despawn(obj.ID) // idempotent
}

func TestSpawnIDsUnique(t *testing.T) {
	w := New()
	seen := make(map[uint64]bool)
	for i := 0; i < 100; i++ {
		obj := w.SpawnFor()
		if seen[obj.ID] {
			t.Fatalf("duplicate id %d", obj.ID)
		}
		seen[obj.ID] = true
	}
	if w.Count() != 100 {
		t.Fatalf("want 100 objects, got %d", w.Count())
	}
}

func TestMoveTowardAndArrive(t *testing.T) {
	w := New()
	obj := w.SpawnFor() // at origin, armed dev skiff
	// Dev spawns move at their derived maxSpeed (thrust/mass); read it rather than
	// hardcoding, so the assertion survives loadout tuning.
	speed := w.objects[obj.ID].attrs.maxSpeed
	if speed <= 0 {
		t.Fatalf("dev spawn should be mobile, got maxSpeed %v", speed)
	}
	step := int64(math.Round(speed))
	w.SetTarget(obj.ID, 1000, 0)

	after, _ := tickGet(w, obj.ID, time.Second)
	if after.X != step || after.Y != 0 {
		t.Fatalf("after 1 tick: want (%d,0), got (%d,%d)", step, after.X, after.Y)
	}

	// Plenty of 1s ticks to cover the 1000-unit distance; the object then halts
	// exactly on the target (no overshoot) and stays put on further ticks.
	for i := 0; i < 20; i++ {
		w.Tick(time.Second)
	}
	arrived, _ := w.Get(obj.ID)
	if arrived.X != 1000 || arrived.Y != 0 {
		t.Fatalf("after arrival: want (1000,0), got (%d,%d)", arrived.X, arrived.Y)
	}
	again, _ := tickGet(w, obj.ID, time.Second)
	if again != arrived {
		t.Fatalf("moved past target: was %+v, now %+v", arrived, again)
	}
}

func TestStopHalts(t *testing.T) {
	w := New()
	obj := w.SpawnFor()
	step := int64(math.Round(w.objects[obj.ID].attrs.maxSpeed))
	w.SetTarget(obj.ID, 0, 10000)

	moved, _ := tickGet(w, obj.ID, time.Second)
	if moved.Y != step {
		t.Fatalf("want Y=%d after one tick, got %d", step, moved.Y)
	}
	w.Stop(obj.ID)
	halted, _ := tickGet(w, obj.ID, time.Second)
	if halted != moved {
		t.Fatalf("Stop did not halt: was %+v, now %+v", moved, halted)
	}
}

// TestLoadAndObserve verifies DB-loaded objects keep their ids/positions, Observe
// excludes the observer and gates by distance, and dev spawns stay out of the
// database id range.
func TestLoadAndObserve(t *testing.T) {
	w := New()
	w.Load([]Seed{
		{ID: 10, X: 100, Y: 0},
		{ID: 20, X: 0, Y: 200},
		{ID: 30, X: -50, Y: -50},
		{ID: 40, X: 100000, Y: 0}, // far out of range of the others
	})
	if w.Count() != 4 {
		t.Fatalf("after load: want 4 objects, got %d", w.Count())
	}

	got, ok := w.Get(20)
	if !ok || got.X != 0 || got.Y != 200 {
		t.Fatalf("Get(20) = %+v, ok=%v; want (0,200)", got, ok)
	}

	// Object 20 sees the two nearby objects (10, 30) — excluding self (20) and the
	// out-of-range one (40).
	ns := w.Observe(20, nil, 0, 0).Contacts
	if len(ns) != 2 {
		t.Fatalf("Observe(20): want 2 (nearby, minus self and far), got %d: %+v", len(ns), ns)
	}
	for _, n := range ns {
		if n.ID == 20 {
			t.Fatalf("Observe(20) included self")
		}
		if n.ID == 40 {
			t.Fatalf("Observe(20) included the out-of-range object 40")
		}
	}

	// A missing observer sees nothing.
	if got := w.Observe(999, nil, 0, 0); got.Alive || got.Contacts != nil {
		t.Fatalf("Observe(missing): want nothing, got %+v", got)
	}

	// A later spawn must not land in the database id range.
	if sp := w.SpawnFor(); sp.ID <= ephemeralIDBase {
		t.Fatalf("SpawnFor after load: want id > %d, got %d", ephemeralIDBase, sp.ID)
	}
}

// TestDevSpawnDoesNotAliasDatabaseID covers seeding while the server runs: the
// world booted empty, a bot has spawned, and an account now resolves to database
// object 1. That id must not resolve to the bot's ship.
func TestDevSpawnDoesNotAliasDatabaseID(t *testing.T) {
	w := New()
	bot := w.SpawnFor()
	if st, ok := w.Get(1); ok {
		t.Fatalf("unloaded database id 1 resolved to %+v (bot id %d)", st, bot.ID)
	}
}

// tickGet advances the world by dt and returns the object's resulting state.
func tickGet(w *World, id uint64, dt time.Duration) (ObjectState, bool) {
	w.Tick(dt)
	return w.Get(id)
}

// TestConcurrentAccess exercises the mutex under -race.
func TestConcurrentAccess(t *testing.T) {
	w := New()

	// A concurrent ticker mutates positions while sessions spawn, steer, read,
	// and despawn — the data-race surface this slice introduces.
	stop := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Add(1)
	go func() {
		defer ticker.Done()
		for {
			select {
			case <-stop:
				return
			default:
				w.Tick(10 * time.Millisecond)
			}
		}
	}()

	var workers sync.WaitGroup
	for i := 0; i < 50; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			obj := w.SpawnFor()
			w.SetTarget(obj.ID, 1000, 1000)
			_, _ = w.Get(obj.ID)
			_ = w.Count()
			w.Stop(obj.ID)
			w.Despawn(obj.ID)
		}()
	}
	workers.Wait()
	close(stop)
	ticker.Wait()

	if w.Count() != 0 {
		t.Fatalf("want 0 objects after concurrent spawn/despawn, got %d", w.Count())
	}
}

// TestSpawnAtSpawnPoint: dev/bot ships appear at the starting sector's centre, far
// from the galactic origin, and still move precisely there.
func TestSpawnAtSpawnPoint(t *testing.T) {
	w := New()
	if st := w.SpawnFor(); st.X != 0 || st.Y != 0 {
		t.Fatalf("without a sector: want the origin, got (%d,%d)", st.X, st.Y)
	}

	const cx, cy = int64(-4_109_000_000), int64(-1_086_000_000)
	w.SetSpawnPoint(cx, cy)
	st := w.SpawnFor()
	if st.X != cx || st.Y != cy {
		t.Fatalf("want spawn at (%d,%d), got (%d,%d)", cx, cy, st.X, st.Y)
	}

	w.SetTarget(st.ID, cx+100, cy-50)
	for i := 0; i < 50; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if got, _ := w.Get(st.ID); got.X != cx+100 || got.Y != cy-50 {
		t.Fatalf("move far from the origin: want (%d,%d), got (%d,%d)", cx+100, cy-50, got.X, got.Y)
	}
}
