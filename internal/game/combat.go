package game

import (
	"log/slog"
	"math"
	"sort"
)

// Combat resolution (server-authoritative). Clients and bots send only intent —
// SetFire/CeaseFire; Tick decides who hits, how much damage lands, and who dies.
// Every undecided number/formula is a PLACEHOLDER behind a single named helper
// (resolveHit, applyDamage, deriveMaxHealth) so locking a design TBD is a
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

// coolWeapons advances each weapon's cooldown toward ready over dt, sizing the
// per-weapon slice to the current fitting. Runs every tick for every object.
func (o *Object) coolWeapons(dt float64) {
	if len(o.cooldowns) != len(o.attrs.weapons) {
		o.cooldowns = make([]float64, len(o.attrs.weapons))
	}
	for i := range o.cooldowns {
		if o.cooldowns[i] > 0 {
			if o.cooldowns[i] -= dt; o.cooldowns[i] < 0 {
				o.cooldowns[i] = 0
			}
		}
	}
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
		for i := range attacker.attrs.weapons {
			wep := attacker.attrs.weapons[i]
			if attacker.cooldowns[i] > 0 {
				continue // still cooling down
			}
			if distSq(attacker, target) > wep.weaponRange*wep.weaponRange {
				continue // out of this weapon's reach
			}
			if !attacker.consumeAmmo(wep) {
				continue // no ammo — a no-op shot (the weapon stays ready)
			}
			attacker.cooldowns[i] = wep.cooldown
			if !resolveHit(attacker, target, w.rng) {
				continue // missed — ammo spent, no damage, no event
			}
			applyDamage(target, wep.damage)
			target.dirty = true // health/shield changed — flag for write-back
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

// consumeAmmo removes one shot's ammo from cargo, returning false (a no-op shot)
// when the weapon needs ammo the object lacks. A weapon with no AmmoItem always
// "has ammo" (e.g. a future energy weapon). The ship gets lighter by the shot, so mass
// and speed always match the hold and a scan adds up. Hull strength stays as loaded:
// firing must not weaken the ship.
func (o *Object) consumeAmmo(wep weaponSpec) bool {
	if wep.ammoItem == "" || wep.ammoPerShot <= 0 {
		return true
	}
	for i := range o.cargo {
		if o.cargo[i].Item == wep.ammoItem && o.cargo[i].Quantity >= wep.ammoPerShot {
			o.cargo[i].Quantity -= wep.ammoPerShot
			o.cargoRev++
			o.attrs.totalMass -= o.cargo[i].UnitMass * wep.ammoPerShot
			if o.attrs.thrusterActive {
				o.attrs.maxSpeed = speedFor(o.attrs.thrust, o.attrs.totalMass)
			}
			return true
		}
	}
	return false
}

// shotMass is the mass of the ammunition used since the attributes were last derived.
func (o *Object) shotMass() int64 { return o.attrs.loadedMass - o.attrs.totalMass }

// applyDamage runs the PLACEHOLDER damage pipeline: the shield absorbs first (a
// depletable buffer, power.md), the overflow cuts hull. No armour layer and no
// weapon-triangle / defence-class modifier yet — both parked TBDs
// (domain-model.md/world.md). Keep the whole pipeline here so locking the model
// is a one-function change.
func applyDamage(target *Object, dmg float64) {
	if dmg <= 0 {
		return
	}
	if target.shield > 0 {
		if target.shield >= dmg {
			target.shield -= dmg
			return
		}
		dmg -= target.shield
		target.shield = 0
	}
	target.health -= dmg
}

// resolveHit is the PLACEHOLDER hit roll (author decision — do not treat as
// final): a shot lands when rng() falls under the hit chance. rng returns [0,1)
// and is injected so tests are deterministic.
func resolveHit(attacker, target *Object, rng func() float64) bool {
	return rng() < hitChance(attacker, target)
}

// hitChance is the PLACEHOLDER hit-chance formula. Interim: a base chance nudged
// up against a more massive (bigger, easier-to-hit) target — the size-vs-hit-
// chance idea from objects.md, using target mass as the size proxy (a small ship
// is harder to hit). The real formula (weapon size class vs target size class,
// tracking, signature) is a parked TBD; kept behind this one helper.
func hitChance(attacker, target *Object) float64 {
	_ = attacker // attacker weapon-size term is parked (needs WeaponClass, TBD)
	const base, ceiling, massScale = 0.6, 0.95, 20000.0
	c := base + (ceiling-base)*(1-math.Exp(-float64(target.attrs.totalMass)/massScale))
	if c > ceiling {
		c = ceiling
	}
	return c
}

// distSq is the squared distance between two objects (compared against squared
// ranges, avoiding a sqrt).
func distSq(a, b *Object) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	return dx*dx + dy*dy
}
