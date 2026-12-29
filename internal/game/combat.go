package game

import (
	"log/slog"
	"math"
	"sort"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// Combat resolution (server-authoritative). Clients and bots send only intent —
// SetFire/CeaseFire; Tick decides who hits, how much damage lands, and who dies.
// Every undecided number/formula is a PLACEHOLDER behind a single named helper
// (hitChance, applyDamage, damageShare, deriveMaxHealth) so locking a design TBD is a
// one-function change (see the plan's "Parked TBDs"). Called under World.mu.

// EventKind distinguishes the discrete occurrences streamed to clients (see Event).
type EventKind uint8

const (
	EventDamaged   EventKind = iota // TargetID took a hit from SourceID
	EventDestroyed                  // TargetID was destroyed by SourceID
	EventScanned                    // TargetID noticed that SourceID scans it; for TargetID only
)

// Event is a discrete occurrence the sessions stream to clients. Live health/shield
// ride the perception beacons (ObjectUpdate); these events carry what the beacon diff
// can't express (a hit landed; this object blew up rather than merely leaving sensor
// range).
type Event struct {
	Kind     EventKind
	TargetID uint64
	SourceID uint64 // 0 = the observer does not see who did it
}

// loggedEvent is an Event together with who could see it when it happened. That
// cannot be worked out later: a client that delays its connection would otherwise
// learn about fights it was nowhere near when it catches up.
type loggedEvent struct {
	Event
	seq       uint64
	witnesses map[uint64]witness // by observer id
}

// witness says which side of an event an observer saw. The target sees its own side
// anyway.
type witness struct{ target, source bool }

// eventLogCap bounds the retained event stream. Sessions poll at the tick rate,
// so they never fall this far behind; older events are trimmed (a slow reader
// only misses juice — destruction still surfaces as an ObjectLeave beacon).
const eventLogCap = 512

// SetFire tells the object to engage targetID with every ready weapon each tick
// (continuous fire until CeaseFire, or the target leaves perception/range or
// dies). Intent only — Tick resolves it. A no-op if the object is gone.
func (w *World) SetFire(id, targetID uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if obj, ok := w.objects[id]; ok {
		obj.targetID = targetID
		obj.firing = targetID != 0 && targetID != id
	}
}

// SetRNG replaces the hit-resolution RNG (rng returns a value in [0,1)).
// Primarily for tests and reproducibility; production uses the default
// (math/rand). Ignores a nil rng.
func (w *World) SetRNG(rng func() float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if rng != nil {
		w.rng = rng
	}
}

// CeaseFire clears the object's fire intent. A no-op if it is gone.
func (w *World) CeaseFire(id uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if obj, ok := w.objects[id]; ok {
		obj.firing = false
		obj.targetID = 0
	}
}

// EventSeq returns the current event sequence, a session's initial cursor so it only
// receives events produced after it connected.
func (w *World) EventSeq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eventSeq
}

// eventsFor returns the events after cursor that observer may know about, and the new
// cursor. Caller holds w.mu.
func (w *World) eventsFor(observer, cursor uint64) ([]Event, uint64) {
	var out []Event
	for _, e := range w.eventLog {
		if e.seq <= cursor {
			continue
		}
		saw := e.witnesses[observer]
		if e.TargetID != observer && (!saw.target || e.Kind == EventScanned) {
			continue
		}
		known := e.Event
		if e.SourceID != observer && !saw.source {
			known.SourceID = 0
		}
		out = append(out, known)
	}
	return out, w.eventSeq
}

// logEvent appends an event to the bounded log, together with everybody whose passive
// sensors reach one of the two sides. The margin is included: whether an observer
// really had the contact is up to its session. Caller holds w.mu.
func (w *World) logEvent(kind EventKind, target, source *Object) {
	witnesses := map[uint64]witness{}
	for id, o := range w.objects {
		saw := witness{
			target: o != target && o.stillSees(target, SensorContact) > SensorNone,
			source: o != source && o.stillSees(source, SensorContact) > SensorNone,
		}
		if saw != (witness{}) {
			witnesses[id] = saw
		}
	}
	w.eventSeq++
	w.eventLog = append(w.eventLog, loggedEvent{
		Event: Event{Kind: kind, TargetID: target.ID, SourceID: source.ID}, seq: w.eventSeq, witnesses: witnesses,
	})
	if len(w.eventLog) > eventLogCap {
		w.eventLog = w.eventLog[len(w.eventLog)-eventLogCap:]
	}
}

// coolWeapons advances the cooldowns toward ready over dt. Those of weapons that are
// switched off go on, too. Runs every tick for every object.
func (o *Object) coolWeapons(dt float64) {
	for slot, left := range o.cooldowns {
		if left -= dt; left > 0 {
			o.cooldowns[slot] = left
		} else {
			delete(o.cooldowns, slot)
		}
	}
}

// startCooldown makes the weapon in a slot wait the given time before its next shot.
func (o *Object) startCooldown(slot slotRef, seconds float64) {
	if o.cooldowns == nil {
		o.cooldowns = map[slotRef]float64{}
	}
	o.cooldowns[slot] = seconds
}

// fillEnergy charges the energy store with the spare power of dt.
func (o *Object) fillEnergy(dt float64) {
	o.energy = min(o.energy+o.attrs.spare()*dt, o.attrs.energyCapacity)
}

// resolveCombat runs one round of weapon fire for every firing object, then
// removes anything destroyed. Iteration is id-ordered so resolution is
// deterministic (fair, and reproducible in tests). Caller holds w.mu.
func (w *World) resolveCombat() {
	ids := make([]uint64, 0, len(w.objects))
	for id := range w.objects {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	destroyed := map[*Object]*Object{} // victim → killer
	for _, aid := range ids {
		attacker := w.objects[aid]
		if attacker == nil || !attacker.firing || attacker.targetID == 0 {
			continue
		}
		target, ok := w.objects[attacker.targetID]
		if !ok {
			// Target gone (left the world / destroyed earlier this pass) — disengage.
			attacker.firing, attacker.targetID = false, 0
			continue
		}
		if _, dead := destroyed[target]; dead {
			continue // already destroyed this tick
		}
		if attacker.stillSees(target, SensorContact) == SensorNone {
			// Contact lost. Holding on to the target would fire at it as soon as it
			// comes back, and so tell the player that the new contact is the old ship.
			attacker.firing, attacker.targetID = false, 0
			continue
		}
		if attacker.sees(target) < SensorSilhouette {
			continue // a rough position cannot be aimed at
		}
		for _, wep := range attacker.attrs.weapons {
			if attacker.cooldowns[wep.slot] > 0 {
				continue // still cooling down
			}
			if distSq(attacker, target) > wep.weaponRange*wep.weaponRange {
				continue // out of this weapon's reach
			}
			if !attacker.consumeShot(wep) {
				continue // no ammo or energy — a no-op shot (the weapon stays ready)
			}
			attacker.startCooldown(wep.slot, wep.cooldown)
			attacker.lastFight, attacker.fought = w.clock, true
			if !resolveHit(wep, target, w.rng) {
				// Missed: ammo spent, no damage, no event. The target must not notice it by
				// other means either, so this is no fight for it (see combatWait).
				continue
			}
			applyDamage(target, wep.class, wep.damage)
			target.dirty = true // health/shield/armour changed — flag for write-back
			target.lastFight, target.fought = w.clock, true
			w.logEvent(EventDamaged, target, attacker)
			if target.health <= 0 {
				destroyed[target] = attacker
				break // target dead — stop firing the rest at it
			}
		}
	}

	// Report before removing anything, so ships that destroy each other both see it.
	for victim, killer := range destroyed {
		w.logEvent(EventDestroyed, victim, killer)
	}
	for victim, killer := range destroyed {
		if victim.persistent {
			w.pendingDeletes[victim.ID] = true // DB-backed → remove its row on the next flush
		}
		delete(w.objects, victim.ID) // its cargo ceases to exist (no loot drop, items.md)
		slog.Info("object destroyed", "id", victim.ID, "killer", killer.ID)
		for _, o := range w.objects {
			if o.targetID == victim.ID { // anyone still aiming at the wreck disengages
				o.firing, o.targetID = false, 0
			}
		}
	}
}

// consumeShot takes what one shot costs, ammunition from the hold and energy from the
// store, returning false (a no-op shot) and taking nothing when either is short. The ship
// gets lighter by the shot, so mass and speed always match the hold and a scan adds up.
func (o *Object) consumeShot(wep weaponSpec) bool {
	if o.energy < wep.energyPerShot {
		return false
	}
	if wep.ammoItem != "" && wep.ammoPerShot > 0 {
		stack := o.findAmmo(wep)
		if stack == nil {
			return false
		}
		stack.Quantity -= wep.ammoPerShot
		o.cargoChanged()
		o.attrs.totalMass -= stack.UnitMass * wep.ammoPerShot
		o.attrs.maxSpeed = speedFor(o.attrs.thrust, o.attrs.totalMass)
	}
	o.energy -= wep.energyPerShot
	return true
}

// findAmmo returns a stack with enough ammunition for a shot, or nil.
func (o *Object) findAmmo(wep weaponSpec) *Cargo {
	for i := range o.cargo {
		if o.cargo[i].Item == wep.ammoItem && o.cargo[i].Quantity >= wep.ammoPerShot {
			return &o.cargo[i]
		}
	}
	return nil
}

// layers is how much of a weapon's damage counts against each layer of a target.
type layers struct{ shield, armour, hull float64 }

// damageShare is the weapon triangle (docs/modules.md). PLACEHOLDER numbers.
var damageShare = map[string]layers{
	catalog.Cannon:  {shield: 0.75, armour: 1.5, hull: 1},
	catalog.Laser:   {shield: 1.5, armour: 0.6, hull: 1},
	catalog.Missile: {shield: 1, armour: 1, hull: 1.25},
}

// applyDamage takes a hit through shield, armour and hull. What breaks a layer goes on to
// the next one with the part of the damage that was not needed, and counts there by the
// next layer's own share. Hull can go below zero (destroyed).
func applyDamage(target *Object, class string, dmg float64) {
	if dmg <= 0 {
		return
	}
	share, ok := damageShare[class]
	if !ok {
		share = layers{1, 1, 1}
	}
	absorb := func(layer, share float64) (left float64) {
		if hit := dmg * share; hit <= layer {
			dmg = 0
			return layer - hit
		}
		dmg -= layer / share
		return 0
	}
	target.shield = absorb(target.shield, share.shield)
	// Of armour that is partly switched off only the running plates take the hit, and
	// what the others had left is gone (see armourNow).
	if dmg > 0 && target.armourNow() > 0 {
		target.armour = absorb(target.armourNow(), share.armour)
	}
	target.health -= dmg * share.hull
}

// resolveHit is the hit roll: a shot lands when rng() falls under the hit chance. rng
// returns [0,1) and is injected so tests are deterministic.
func resolveHit(wep weaponSpec, target *Object, rng func() float64) bool {
	return rng() < hitChance(wep, target)
}

// missileSizeChance is how often a missile hits a ship of a size class that stands
// still. missileDodgeSpeed is the speed that halves it. PLACEHOLDER numbers.
var missileSizeChance = map[string]float64{"S": 0.62, "N": 0.66, "B": 0.95, "H": 0.98, "M": 1}

const missileDodgeSpeed = 260.0

// hitChance is the PLACEHOLDER hit-chance formula.
//
// Cannons and lasers have a base chance that rises with the target's mass (the
// size-vs-hit-chance idea from objects.md). Missiles depend on size class and speed: they
// hit large, slow ships well and small, fast ones badly. The speed is what the ship is
// capable of, not what it does at the moment: movement is by click, and a pilot should
// not have to click all the time to dodge.
func hitChance(wep weaponSpec, target *Object) float64 {
	if wep.class == catalog.Missile {
		size, _ := target.class()
		chance, ok := missileSizeChance[size]
		if !ok {
			chance = missileSizeChance["N"]
		}
		dodge := target.attrs.maxSpeed / missileDodgeSpeed
		return chance / (1 + dodge*dodge)
	}
	const base, ceiling, massScale = 0.6, 0.95, 20000.0
	return base + (ceiling-base)*(1-math.Exp(-float64(target.attrs.totalMass)/massScale))
}

// distSq is the squared distance between two objects (compared against squared
// ranges, avoiding a sqrt).
func distSq(a, b *Object) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	return dx*dx + dy*dy
}
