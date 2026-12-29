// Package game holds the authoritative in-memory world state and the tick loop.
package game

import (
	"context"
	"log/slog"
	"math"
	"math/rand"
	randv2 "math/rand/v2"
	"sync"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// Dev/offline spawns (bots, offline auth) have no DB-loaded ship to derive from,
// so they are fitted as a standard armed skiff composed from the catalog — a
// fully mobile, armed, destroyable combatant (the Phase-5 bots fight with this),
// rather than the old inert bare hull. Numbers live in the catalog.
const (
	devSpawnClass    = "skiff"
	devSpawnAmmoItem = "ammunition"
	devSpawnAmmoQty  = 200
)

// devSpawnModuleKeys is the dev/offline loadout: generator + shield + thruster +
// turret + sensor (fits the skiff's 3 internal + 2 external slots).
var devSpawnModuleKeys = []string{
	"gen_hydrogen_basic", "shield_basic", "thruster_ion", "turret_basic", "sensor_basic",
}

// Object is a single unit of simulation (see docs/objects.md — everything is an
// object): id + position + an optional move target, plus its per-instance fitting
// (modules + cargo) and the attributes DERIVED and cached from that fitting.
//
// Position is kept as float64 for precise per-tick integration; the wire Vec2
// (int64) is produced by rounding in snapshot.
type Object struct {
	ID uint64

	x, y      float64 // authoritative position (world units)
	tx, ty    float64 // current move target
	hasTarget bool    // whether the object is steering toward (tx, ty)

	name     string   // objects.name — titles the info/scan panel, others learn it by scanning
	typeKey  string   // object_class.key — carried on the wire for client sprites
	baseMass int64    // class base mass (fitting mass adds to it)
	modules  []Module // installed modules (per-instance fitting)
	cargo    []Cargo  // cargo stacks (per-instance)
	attrs    attrs    // derived + cached from baseMass+modules+cargo (recompute)

	slots         []catalog.Slot // slot capacity of the hull class
	cargoCapacity int64          // hold volume of the hull class

	// Change counters, so a session can ask "anything new?" without comparing
	// content (see InfoSince, CargoSince). recompute advances infoRev; whoever
	// changes cargo must advance cargoRev.
	infoRev  uint64
	cargoRev uint64

	// Combat current-value state (the derived CAPS live in attrs). health is the
	// live hull — destroyed at <= 0; shield is the live buffer, recharging toward
	// attrs.shieldCapacity each tick (see rechargeShield). Stamped full on entry
	// unless a persisted value survives (stampFull / Load).
	health float64
	shield float64

	// Combat intent + live weapon state (set via SetFire/CeaseFire, resolved in
	// Tick — server-authoritative; clients/bots send intent only). cooldowns is
	// index-aligned to attrs.weapons: remaining seconds until each turret can fire.
	targetID  uint64
	firing    bool
	cooldowns []float64

	// Sensors: the reference point of the rough position (see trackRough), what the
	// last false scan of this object said, and when it was last warned about each ship
	// that scans it.
	roughX, roughY float64
	roughSet       bool
	lastLie        lie
	scanWarned     map[uint64]time.Time

	// Persistence: persistent is true for DB-loaded objects (they own a row);
	// dev/offline spawns are false and never written back. dirty marks that the
	// server-authoritative live state (position/health/shield) changed since the
	// last flush (see flushState). Set on move/recharge/damage.
	persistent bool
	dirty      bool
}

// ObjectState is a complete snapshot of an Object, for its owner only: rounded
// position, class key and combat stats. What others get is a Contact (sensors.go).
type ObjectState struct {
	ID      uint64
	X, Y    int64
	TypeKey string
	Stats   CombatStats
}

// CombatStats is the wire-ready combat snapshot of an object: live values with
// their derived caps (so the client renders bars/rings without the caps) plus
// faction (radar standing; 0 until factions land). Comparable — a beacon is sent when
// it changes.
type CombatStats struct {
	Health, MaxHealth float64
	Shield, MaxShield float64
	Power, MaxPower   float64
	Faction           uint32
}

// snapshot returns the wire-ready state of o.
func (o *Object) snapshot() ObjectState {
	return ObjectState{ID: o.ID, X: round(o.x), Y: round(o.y), TypeKey: o.typeKey, Stats: o.combatStats()}
}

// combatStats builds the wire combat snapshot from live state + derived caps.
// power is production headroom (spare = production − draw, floored at 0); the
// power model is a placeholder (power.md).
func (o *Object) combatStats() CombatStats {
	spare := o.attrs.powerProduction - o.attrs.powerDraw
	if spare < 0 {
		spare = 0
	}
	return CombatStats{
		Health: o.health, MaxHealth: o.maxHealth(),
		Shield: o.shield, MaxShield: o.maxShield(),
		Power: spare, MaxPower: o.attrs.powerProduction,
		Faction: 0, // TBD until factions land (docs/factions.md)
	}
}

func round(v float64) int64 { return int64(math.Round(v)) }

// maxShield is the object's shield capacity (the derived cap the live shield
// recharges toward).
func (o *Object) maxShield() float64 { return o.attrs.shieldCapacity }

// maxHealth is the object's hull capacity (see deriveMaxHealth).
func (o *Object) maxHealth() float64 { return deriveMaxHealth(o) }

// healthBaseFloor / healthPerMass are PLACEHOLDER hull-capacity coefficients
// (author decision — do not treat as final): a small base floor so even a bare
// hull is not instantly dead, plus a fraction of total mass so a bigger hull is
// tankier (size-aware, docs/objects.md).
const (
	healthBaseFloor = 100.0
	healthPerMass   = 0.5
)

// deriveMaxHealth is the PLACEHOLDER hull-capacity derivation. Interim: base floor
// + a fraction of derived total mass — deterministic, not invented balance. The
// real model (a hull/armour MODULE param + a class base, module-derived per
// docs/domain-model.md) is a parked TBD; keep the whole rule inside this one
// helper so locking that decision is a one-function change.
func deriveMaxHealth(o *Object) float64 {
	return healthBaseFloor + healthPerMass*float64(o.attrs.loadedMass)
}

// stampFull sets the object to full hull and shield from its derived caps. Used
// when an object enters the world with no persisted combat state — a fresh dev
// spawn, or a DB row whose health/shield are NULL (Load).
func (o *Object) stampFull() {
	o.health = o.maxHealth()
	o.shield = o.maxShield()
}

// rechargeShield charges the shield toward its capacity over dt at the derived
// recharge rate. PLACEHOLDER dynamics (power.md TBD): recharge halts when the
// shield is cut by overdraw or there is no spare power (production ≤ draw); the
// real fuel-burn / energy-buffer model is parked. Clamps at capacity.
func (o *Object) rechargeShield(dt float64) {
	cap := o.attrs.shieldCapacity
	if !o.attrs.shieldActive || o.attrs.shieldRecharge <= 0 || o.shield >= cap {
		return
	}
	if o.attrs.powerProduction-o.attrs.powerDraw <= 0 {
		return // no spare power to feed the shield
	}
	o.shield += o.attrs.shieldRecharge * dt
	if o.shield > cap {
		o.shield = cap
	}
	o.dirty = true // shield changed — flag for write-back
}

// ephemeralIDBase is where ids for non-persistent, dev-spawned objects start.
// PostgreSQL hands out row ids from 1 and may do so while the server is running
// (e.g. a seed), so the two ranges are kept disjoint: otherwise an account whose
// ship is not loaded yet could be handed a bot's object that shares its id. 2^48
// fits a signed bigint and stays exact in JavaScript numbers.
const ephemeralIDBase uint64 = 1 << 48

// World is the authoritative, in-memory mirror of the *active slice* of the
// universe. PostgreSQL is the single source of truth; this holds only the
// objects in active areas (see docs/server.md, docs/database.md). For now the
// store is in-memory only and ids are not durable across restarts; the
// PostgreSQL object store is a later slice.
type World struct {
	mu      sync.Mutex
	objects map[uint64]*Object
	nextID  uint64 // last id given to a dev spawn (see ephemeralIDBase)

	// spawnX/Y is where dev/offline spawns appear (see SetSpawnPoint).
	spawnX, spawnY float64

	// Interest management: what an observer gets depends on its sensors (see Observe).
	// TODO: active-area clusters and a spatial index (Observe is O(n) per observer —
	// fine for the single starting sector).

	// Combat: rng is the injectable hit-resolution source (deterministic in tests);
	// eventLog is the bounded event stream sessions drain by cursor (see combat.go).
	rng      func() float64
	eventLog []loggedEvent
	eventSeq uint64

	// decoyRNG makes up false scan details (see decoy.go).
	decoyRNG *randv2.Rand

	// Persistence write-back (see flushState / runWriter). writer is nil when
	// persistence is disabled (tests/dev). pendingDeletes holds DB-backed ids
	// destroyed since the last flush, to remove their rows.
	writer         StateWriter
	pendingDeletes map[uint64]bool
}

// StateWriter persists server-authoritative live state back to the datastore
// (PostgreSQL). *db.Pool satisfies it structurally; a fake is used in tests. All
// calls run OFF the tick loop (a separate writer goroutine, see runWriter) so a
// slow write never stalls the simulation (docs/server.md, docs/database.md).
type StateWriter interface {
	UpdateObjectState(ctx context.Context, id uint64, x, y, health, shield int64) error
	DeleteObject(ctx context.Context, id uint64) error
}

// New creates an empty world. Real startup loads the world setting and
// active-area objects from the database.
func New() *World {
	return &World{objects: make(map[uint64]*Object), nextID: ephemeralIDBase, rng: rand.Float64, pendingDeletes: map[uint64]bool{},
		decoyRNG: randv2.New(randv2.NewPCG(randv2.Uint64(), randv2.Uint64()))}
}

// SetWriter attaches the persistence writer (nil disables write-back — the
// default for tests/dev). Call once at startup, before Run.
func (w *World) SetWriter(writer StateWriter) { w.writer = writer }

// SetSpawnPoint sets where dev/offline spawns appear: the centre of the starting
// sector. Without it they appear at the galactic origin, which is only right for a
// world with no sectors. Safe for concurrent use.
func (w *World) SetSpawnPoint(x, y int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.spawnX, w.spawnY = float64(x), float64(y)
}

// SpawnFor creates a fresh object for a connecting client at the spawn point (see
// SetSpawnPoint) and returns its wire-ready state. Safe for concurrent use.
func (w *World) SpawnFor() ObjectState {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextID++
	obj := newDevObject(w.nextID)
	obj.x, obj.y = w.spawnX, w.spawnY
	w.objects[obj.ID] = obj
	return obj.snapshot()
}

// newDevObject builds a fresh dev/offline-spawn object: a standard armed skiff
// composed from the catalog (see devSpawnModuleKeys), carrying ammunition to
// fire, with full hull/shield stamped from its derived caps. Used when a
// connection has no DB-loaded ship (dev/offline auth, dispatcher bots) so those
// objects are mobile, armed, and destroyable rather than inert.
func newDevObject(id uint64) *Object {
	// It needs a name: a scan that finds none would tell a bot from a player.
	obj := &Object{ID: id, typeKey: devSpawnClass, name: shipNames[randv2.IntN(len(shipNames))]}
	if c, ok := catalog.ClassByKey(devSpawnClass); ok {
		obj.baseMass = c.BaseMass
		obj.slots = c.Slots
		obj.cargoCapacity = c.BaseCargoVolume
	}
	nextSlot := map[string]int{} // next free slot index per slot kind
	for _, k := range devSpawnModuleKeys {
		if m, ok := catalog.ModuleByKey(k); ok {
			obj.modules = append(obj.modules, Module{
				Key: m.Key, Name: m.Name, SizeClass: m.SizeClass,
				SlotKind: m.SlotKind, SlotIndex: nextSlot[m.SlotKind],
				Mass: m.Mass, Params: m.Params,
			})
			nextSlot[m.SlotKind]++
		}
	}
	if it, ok := catalog.ItemByKey(devSpawnAmmoItem); ok {
		obj.cargo = append(obj.cargo, Cargo{
			Item: it.Key, Name: it.Name, UnitMass: it.Mass, UnitVolume: it.Volume, Quantity: devSpawnAmmoQty,
		})
	}
	obj.recompute()
	obj.stampFull()
	return obj
}

// Despawn removes the object with the given id (called when its controlling
// connection drops — no persistence yet). A no-op if it is already gone.
func (w *World) Despawn(id uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.objects, id)
}

// Seed is a DB-loaded object to prime into the world at boot: id, position, class
// key + the class's base mass, slots and hold volume, and the per-instance fitting.
// Load derives the object's attributes from it.
type Seed struct {
	ID       uint64
	X, Y     int64
	Name     string
	TypeKey  string
	BaseMass int64
	Slots    []catalog.Slot
	// CargoCapacity is the hold volume. Loaded cargo may exceed it.
	CargoCapacity int64
	Modules       []Module
	Cargo         []Cargo
	// Persisted combat state (nullable in the DB). nil → stamp full from the
	// derived caps on load; non-nil → resume mid-damage (see docs/database.md,
	// the write-back slice). Ints because the DB column is INT and the wire rounds.
	Health *int64
	Shield *int64
}

// Load inserts objects read from the database at boot, preserving their real ids
// and positions and deriving each object's attributes from its fitting. The DB is
// the single source of truth; this primes the in-memory active slice (see
// docs/database.md). Dev spawns use their own id range (see ephemeralIDBase).
func (w *World) Load(seeds []Seed) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range seeds {
		obj := &Object{
			ID: s.ID, x: float64(s.X), y: float64(s.Y),
			name: s.Name, typeKey: s.TypeKey, baseMass: s.BaseMass, modules: s.Modules, cargo: s.Cargo,
			slots: s.Slots, cargoCapacity: s.CargoCapacity,
			persistent: true, // DB-loaded → owns a row, eligible for write-back
		}
		obj.recompute()
		obj.stampFull() // full hull/shield unless the DB carries persisted values
		if s.Health != nil {
			obj.health = float64(*s.Health)
		}
		if s.Shield != nil {
			obj.shield = float64(*s.Shield)
		}
		w.objects[s.ID] = obj
	}
}

// Get returns the wire-ready state of the object with the given id, and whether
// it exists.
func (w *World) Get(id uint64) (ObjectState, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	obj, ok := w.objects[id]
	if !ok {
		return ObjectState{}, false
	}
	return obj.snapshot(), true
}

// SetTarget tells the object to steer toward (tx, ty), halting on arrival
// (move-to-point intent). A no-op if the object no longer exists.
func (w *World) SetTarget(id uint64, tx, ty int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if obj, ok := w.objects[id]; ok {
		obj.tx, obj.ty = float64(tx), float64(ty)
		obj.hasTarget = true
	}
}

// Stop cancels the object's current move; it holds its current position. A no-op
// if the object no longer exists.
func (w *World) Stop(id uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if obj, ok := w.objects[id]; ok {
		obj.hasTarget = false
	}
}

// Count returns the number of live objects. Primarily for tests/diagnostics.
func (w *World) Count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.objects)
}

// Tick advances the simulation by one step of duration dt. Pacing is tick-based
// with an adaptive per-area rate (see docs/server.md); this stub is fixed-rate.
//
// Movement: each object with a target steers straight toward it at its DERIVED
// maxSpeed (attributes.go — thrust/mass, 0 if the thruster is cut by overdraw),
// snapping exactly to the target (and clearing it) on the tick it would reach or
// overshoot — so it halts on arrival without oscillating.
func (w *World) Tick(dt time.Duration) {
	sec := dt.Seconds()
	if sec <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, obj := range w.objects {
		obj.rechargeShield(sec) // regenerate the shield buffer from spare power
		obj.coolWeapons(sec)    // advance per-weapon cooldowns toward ready
		if !obj.hasTarget {
			continue
		}
		step := obj.attrs.maxSpeed * sec
		if step <= 0 {
			continue // unpowered thruster (overdraw) — can't move
		}
		dx, dy := obj.tx-obj.x, obj.ty-obj.y
		dist := math.Hypot(dx, dy)
		if dist <= step || dist == 0 {
			obj.x, obj.y = obj.tx, obj.ty // arrived
			obj.hasTarget = false
			obj.dirty = true
			continue
		}
		obj.x += dx / dist * step
		obj.y += dy / dist * step
		obj.dirty = true
	}
	for _, obj := range w.objects {
		obj.trackRough()
	}
	// Combat resolves after movement so shots use settled positions (see combat.go).
	// TODO: run power/economy over cached attributes, advance contracts.
	w.resolveCombat()
}

// Run drives the tick loop until ctx is cancelled. When a persistence writer is
// attached it also starts the write-back goroutine (see runWriter).
func (w *World) Run(ctx context.Context) {
	const interval = 100 * time.Millisecond // ~10 Hz placeholder; real rate is adaptive
	t := time.NewTicker(interval)
	defer t.Stop()
	slog.Info("world loop started", "interval", interval)

	if w.writer != nil {
		go w.runWriter(ctx)
	}

	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			slog.Info("world loop stopped")
			return
		case now := <-t.C:
			w.Tick(now.Sub(last))
			last = now
		}
	}
}

// flushInterval is the placeholder write-back cadence (docs/server.md §5 flush
// cadence = TBD). Slow relative to the tick so dirty state coalesces into few
// writes; the writer runs off the tick loop so this never stalls the simulation.
const flushInterval = 2 * time.Second

// runWriter periodically flushes dirty state to the datastore on its OWN
// goroutine, so a slow DB write never blocks the tick loop. A final best-effort
// flush runs on shutdown.
func (w *World) runWriter(ctx context.Context) {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	slog.Info("world writer started", "interval", flushInterval)
	for {
		select {
		case <-ctx.Done():
			w.flushState(context.Background()) // final flush (best-effort)
			slog.Info("world writer stopped")
			return
		case <-t.C:
			w.flushState(ctx)
		}
	}
}

// stateRow is a snapshot of one object's persistent fields, captured under the
// lock so the DB write itself runs unlocked.
type stateRow struct {
	id             uint64
	x, y           int64
	health, shield int64
}

// flushState writes every dirty, DB-backed object's live state and removes the
// rows of destroyed objects. The dirty set + deletes are snapshotted UNDER the
// lock (fast); the DB I/O runs unlocked so the tick loop is never blocked. Only
// server-authoritative fields (position/health/shield) are written — the
// server-vs-admin field-authority reconciliation stays a TBD (docs/database.md).
func (w *World) flushState(ctx context.Context) {
	if w.writer == nil {
		return
	}
	w.mu.Lock()
	var rows []stateRow
	for _, o := range w.objects {
		if o.persistent && o.dirty {
			rows = append(rows, stateRow{o.ID, round(o.x), round(o.y), round(o.health), round(o.shield)})
			o.dirty = false
		}
	}
	var deletes []uint64
	for id := range w.pendingDeletes {
		deletes = append(deletes, id)
		delete(w.pendingDeletes, id)
	}
	w.mu.Unlock()

	for _, r := range rows {
		if err := w.writer.UpdateObjectState(ctx, r.id, r.x, r.y, r.health, r.shield); err != nil {
			slog.Warn("state flush failed", "id", r.id, "err", err)
		}
	}
	for _, id := range deletes {
		if err := w.writer.DeleteObject(ctx, id); err != nil {
			slog.Warn("object delete flush failed", "id", id, "err", err)
		}
	}
}
