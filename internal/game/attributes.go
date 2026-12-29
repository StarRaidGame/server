package game

import "github.com/xuedi/starraid-server/internal/catalog"

// Module is one module installed on an in-memory object: its mass plus the
// behaviour parameters the derivation reads (role inferred from which params are
// set — see catalog.ModuleParams). The identity and slot fields are only shown to
// players; nothing is derived from them.
type Module struct {
	Key       string // module_types.key
	Name      string
	SizeClass string
	SlotKind  string // "internal" / "external"
	SlotIndex int    // counted per slot kind, from 0
	Mass      int64
	Params    catalog.ModuleParams
}

// Cargo is one cargo stack: an item kind, its per-unit mass and volume, and
// quantity. Mass contributes to total mass; the item key lets combat find
// ammunition to consume.
type Cargo struct {
	Item       string // item_types.key (e.g. "ammunition"); "" for unkeyed stacks
	Name       string
	UnitMass   int64
	UnitVolume int64
	Quantity   int64
}

// weaponSpec is one derived, ready-to-fire weapon: the combat-resolution inputs
// pulled out of a turret module's params (see catalog.ModuleParams weapon block).
// Immutable per fitting; the live per-weapon cooldown/ammo state lives on Object.
type weaponSpec struct {
	name        string // display name of the turret module
	damage      float64
	weaponRange float64 // max engagement distance (world units)
	cooldown    float64 // seconds between shots
	ammoItem    string  // cargo item consumed per shot ("" → no ammo required)
	ammoPerShot int64
}

// attrs are the attributes DERIVED from an object's class base + installed
// modules + cargo, cached on the object and recomputed on change (objects.md:
// "computed once, cached on change"). Movement reads maxSpeed; the rest are
// server-internal until a later HUD/protocol slice carries them.
type attrs struct {
	totalMass       int64 // goes down with every shot (see consumeAmmo)
	loadedMass      int64 // total mass when last derived — hull strength follows this one
	thrust          float64
	maxSpeed        float64 // world units/s; 0 if no active thruster
	powerProduction float64
	powerDraw       float64      // actual draw after the overdraw cutoff
	shieldCapacity  float64      // 0 if the shield is cut by overdraw
	shieldRecharge  float64      // Σ recharge rate of active shields (shield units/s)
	scanner         float64      // Σ sensor strength — drives interest management (perception)
	jammer          float64      // Σ jamming strength — shortens the range at which others detect it
	decoy           float64      // Σ decoy strength — weaker sensors get false scan details
	weapons         []weaponSpec // derived turrets — combat resolution reads these
	thrusterActive  bool
	shieldActive    bool
	moduleRunning   []bool // index-aligned to Object.modules: false = cut by overdraw
}

// recompute derives o.attrs from its base mass + modules + cargo. Pure over those
// inputs (no I/O, no clock). Power: generators produce, thruster/shield consume;
// if draw exceeds production, consumers are disabled by fixed priority — thruster
// first, then shield — until draw ≤ production (power.md overdraw cutoff). Speed
// is Σthrust / totalMass while the thruster is powered, else 0; a heavier (laden)
// object is therefore slower than an empty one.
func (o *Object) recompute() {
	mass := o.baseMass
	var production, thrust, thrusterDraw, shieldDraw, shieldCap, shieldRech, scanner, jammer, decoy float64
	var weapons []weaponSpec
	for _, m := range o.modules {
		mass += m.Mass
		p := m.Params
		production += p.PowerOutput
		if p.Thrust > 0 {
			thrust += p.Thrust
			thrusterDraw += p.PowerDraw
		}
		if p.ShieldCapacity > 0 {
			shieldDraw += p.PowerDraw
			shieldCap += p.ShieldCapacity
			shieldRech += p.RechargeRate
		}
		// Sensor/jammer feed interest management (perception), not the movement
		// or overdraw model. Their PowerDraw is not yet in the power budget — the
		// placeholder power model only gates thruster then shield (power.md).
		scanner += p.Scanner
		jammer += p.Jammer
		decoy += p.Decoy
		// Weapons (Damage>0). Not in the power budget yet either; a fitted turret
		// is always ready to fire (combat resolution gates on range/cooldown/ammo).
		if p.Damage > 0 {
			weapons = append(weapons, weaponSpec{
				name:   m.Name,
				damage: p.Damage, weaponRange: p.Range, cooldown: p.Cooldown,
				ammoItem: p.AmmoItem, ammoPerShot: p.AmmoPerShot,
			})
		}
	}
	for _, c := range o.cargo {
		mass += c.UnitMass * c.Quantity
	}

	// Overdraw cutoff: cut the thruster first, then the shield, until the
	// remaining draw fits production.
	thrusterActive, shieldActive := true, true
	if thrusterDraw+shieldDraw > production {
		thrusterActive = false
		if shieldDraw > production {
			shieldActive = false
		}
	}

	// The same decision per module, for display. Whatever the cutoff does not cover
	// (generators, and for now sensors, jammers and turrets) always runs.
	running := make([]bool, len(o.modules))
	for i, m := range o.modules {
		cut := (m.Params.Thrust > 0 && !thrusterActive) || (m.Params.ShieldCapacity > 0 && !shieldActive)
		running[i] = !cut
	}

	o.infoRev++ // the readout is built from what is derived here (see InfoSince)
	o.attrs = attrs{
		totalMass:       mass,
		loadedMass:      mass,
		powerProduction: production,
		scanner:         scanner,
		jammer:          jammer,
		decoy:           decoy,
		weapons:         weapons,
		thrusterActive:  thrusterActive,
		shieldActive:    shieldActive,
		moduleRunning:   running,
	}
	if thrusterActive {
		o.attrs.powerDraw += thrusterDraw
		o.attrs.thrust = thrust
		o.attrs.maxSpeed = speedFor(thrust, mass)
	}
	if shieldActive {
		o.attrs.powerDraw += shieldDraw
		o.attrs.shieldCapacity = shieldCap
		o.attrs.shieldRecharge = shieldRech
	}
	// Live health/shield are current-value state on the object (not derived caps):
	// stamped on entry (stampFull) and charged each tick (rechargeShield). The
	// derived caps this feeds are shieldCapacity (here) and maxHealth (world.go).
}

func speedFor(thrust float64, mass int64) float64 {
	if mass <= 0 {
		return 0
	}
	return thrust / float64(mass)
}
