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
	cargoCapacity int64          // hold volume of the hull class, without cargo bays

	// Change counters, so a session can ask "anything new?" without comparing
	// content (see InfoSince, CargoSince), and the writer knows what to save. recompute
	// advances infoRev; whoever changes cargo or modules must call cargoChanged or
	// fittingChanged.
	infoRev    uint64
	cargoRev   uint64
	fittingRev uint64

	// Combat current-value state (the derived CAPS live in attrs). health is the
	// live hull — destroyed at <= 0; shield is the live buffer, recharging toward
	// attrs.shieldCapacity each tick (see rechargeShield). Stamped full on entry
	// unless a persisted value survives (stampFull / Load).
	// armour lies between them and only gets less; read it with armourNow. energy is
	// the store of energy weapons, filled by spare power.
	health float64
	shield float64
	armour float64
	energy float64

	// Combat intent + live weapon state (set via SetFire/CeaseFire, resolved in
	// Tick — server-authoritative; clients/bots send intent only). cooldowns holds the
	// seconds until the weapon in a slot can fire again; a slot without an entry is ready.
	targetID  uint64
	firing    bool
	cooldowns map[slotRef]float64

	// lastFight is when it last fired or was hit, if it ever did (see combatWait).
	lastFight time.Duration
	fought    bool

	// Sensors: the reference point of the rough position (see trackRough), what the
	// last false scan of this object said, and when it was last warned about each ship
	// that scans it.
	roughX, roughY float64
	roughSet       bool
	lastLie        lie
	scanWarned     map[uint64]time.Time

	// Persistence: persistent is true for DB-loaded objects (they own a row);
	// dev/offline spawns are false and never written back. dirty marks that something
	// that is saved changed since the last flush (see flushState). savedCargo and
	// savedFitting are the revisions of hold and fitting the database has.
	persistent               bool
	dirty                    bool
	savedCargo, savedFitting uint64
}

// cargoChanged and fittingChanged must follow every change of the hold or the modules.
func (o *Object) cargoChanged()   { o.cargoRev++; o.dirty = true }
func (o *Object) fittingChanged() { o.fittingRev++; o.dirty = true }

// ObjectState is a complete snapshot of an Object, for its owner only: rounded
// position, class key and combat stats. What others get is a Contact (sensors.go).
type ObjectState struct {
	ID      uint64
	X, Y    int64
	TypeKey string
	Stats   CombatStats
	// The energy store. Never told to anybody else.
	Energy, MaxEnergy float64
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
	Armour, MaxArmour float64
}

// snapshot returns the wire-ready state of o.
func (o *Object) snapshot() ObjectState {
	return ObjectState{ID: o.ID, X: round(o.x), Y: round(o.y), TypeKey: o.typeKey, Stats: o.combatStats(),
		Energy: o.energy, MaxEnergy: o.attrs.energyCapacity}
}

// combatStats builds the wire combat snapshot from live state + derived caps.
// power is production headroom (spare = production − draw, floored at 0); the
// power model is a placeholder (power.md).
func (o *Object) combatStats() CombatStats {
	return CombatStats{
		Health: o.health, MaxHealth: o.maxHealth(),
		Shield: o.shield, MaxShield: o.maxShield(),
		Power: o.attrs.spare(), MaxPower: o.attrs.powerProduction,
		Armour: o.armourNow(), MaxArmour: o.attrs.armour,
		Faction: 0, // TBD until factions land (docs/factions.md)
	}
}

func round(v float64) int64 { return int64(math.Round(v)) }

// maxShield is the object's shield capacity (the derived cap the live shield
// recharges toward).
func (o *Object) maxShield() float64 { return o.attrs.shieldCapacity }

// maxHealth is the object's hull capacity (see deriveMaxHealth).
func (o *Object) maxHealth() float64 { return deriveMaxHealth(o) }

// armourNow is the armour the running plates offer. o.armour can be more after a plate
// was switched off: it is then still there when the plate is switched on again, so a
// wrong click costs nothing, and nothing is gained either.
func (o *Object) armourNow() float64 { return min(o.armour, o.attrs.armour) }

// healthBaseFloor / healthPerMass are PLACEHOLDER hull-capacity coefficients
// (author decision — do not treat as final).
const (
	healthBaseFloor = 750.0
	healthPerMass   = 0.1
)

// deriveMaxHealth is the PLACEHOLDER hull-capacity derivation: a base floor + a fraction
// of the hull's own mass. Modules and cargo do not count: armour is what a player adds to
// survive longer, and heavy cargo must not do the same. It also means that a refit never
// changes the hull. Keep the whole rule inside this one helper.
func deriveMaxHealth(o *Object) float64 {
	return healthBaseFloor + healthPerMass*float64(o.baseMass)
}

// stampFull sets the object to full hull, shield, armour and energy from its derived
// caps. Used when an object enters the world with no persisted combat state — a fresh dev
// spawn, or a DB row whose health/shield/armour are NULL (Load).
func (o *Object) stampFull() {
	o.health = o.maxHealth()
	o.shield = o.maxShield()
	o.armour = plating(o.modules)
	o.energy = o.attrs.energyCapacity
}

// rechargeShield charges the shield toward its capacity over dt at the derived
// recharge rate. The power for it is what the shield module draws, so a shield that runs
// recharges. Clamps at capacity.
func (o *Object) rechargeShield(dt float64) {
	cap := o.attrs.shieldCapacity
	if o.attrs.shieldRecharge <= 0 || o.shield >= cap {
		return
	}
	o.shield = min(o.shield+o.attrs.shieldRecharge*dt, cap)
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

	// clock is the simulated time since the world started.
	clock time.Duration

	// spawnX/Y is where dev/offline spawns appear (see SetSpawnPoint).
	spawnX, spawnY float64
	spawnLoadout   *loadout // nil = a random one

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

	// Persistence write-back (see persist.go). writer is nil when persistence is disabled
	// (tests/dev). pendingDeletes holds DB-backed ids that were destroyed and whose rows
	// still have to go. saveNow wakes the writer before its next turn.
	writer         StateWriter
	pendingDeletes map[uint64]bool
	saveNow        chan struct{}
}

// New creates an empty world. Real startup loads the world setting and
// active-area objects from the database.
func New() *World {
	return &World{objects: make(map[uint64]*Object), nextID: ephemeralIDBase, rng: rand.Float64,
		pendingDeletes: map[uint64]bool{}, saveNow: make(chan struct{}, 1),
		decoyRNG: randv2.New(randv2.NewPCG(randv2.Uint64(), randv2.Uint64()))}
}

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
	fitting := devLoadouts[randv2.IntN(len(devLoadouts))]
	if w.spawnLoadout != nil {
		fitting = *w.spawnLoadout
	}
	obj := newDevObject(w.nextID, fitting)
	obj.x, obj.y = w.spawnX, w.spawnY
	w.objects[obj.ID] = obj
	return obj.snapshot()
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
	// CargoCapacity is the hold volume of the class, without cargo bays. Loaded cargo may
	// exceed it.
	CargoCapacity int64
	Modules       []Module
	Cargo         []Cargo
	// Persisted combat state (nullable in the DB). nil → stamp full from the
	// derived caps on load; non-nil → resume mid-damage (see docs/database.md,
	// the write-back slice). Ints because the DB column is INT and the wire rounds.
	Health *int64
	Shield *int64
	Armour *int64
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
		// Saved values can be above the maximum if the numbers in the catalog changed.
		if s.Health != nil {
			obj.health = min(float64(*s.Health), obj.maxHealth())
		}
		if s.Shield != nil {
			obj.shield = min(float64(*s.Shield), obj.maxShield())
		}
		if s.Armour != nil {
			obj.armour = min(float64(*s.Armour), plating(obj.modules))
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
	w.clock += dt
	for _, obj := range w.objects {
		obj.rechargeShield(sec)
		obj.fillEnergy(sec)
		obj.coolWeapons(sec) // advance per-weapon cooldowns toward ready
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
// attached it also runs the write-back goroutine (see runWriter), and returns only after
// that has saved the last state.
func (w *World) Run(ctx context.Context) {
	const interval = 100 * time.Millisecond // ~10 Hz placeholder; real rate is adaptive
	t := time.NewTicker(interval)
	defer t.Stop()
	slog.Info("world loop started", "interval", interval)

	if w.writer != nil {
		saved := make(chan struct{})
		go func() { defer close(saved); w.runWriter(ctx) }()
		defer func() { <-saved }()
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
