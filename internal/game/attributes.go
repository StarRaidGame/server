package game

import "github.com/xuedi/starraid-server/internal/catalog"

// Module is one module installed on an in-memory object: its mass plus the
// behaviour parameters the derivation reads (role inferred from which params are
// set — see catalog.ModuleParams).
type Module struct {
	Key       string // module_types.key
	Name      string
	SizeClass string
	SlotKind  string // "internal" / "external"
	SlotIndex int    // counted per slot kind, from 0
	Mass      int64
	Params    catalog.ModuleParams
	Tier      catalog.Tier
	Off       bool // the player switched it off: it gives nothing and keeps its mass
}

// moduleOf returns a module of the catalog, installed in the given slot.
func moduleOf(m catalog.Module, slot int, off bool) Module {
	return Module{Key: m.Key, Name: m.Name, SizeClass: m.SizeClass, SlotKind: m.SlotKind, SlotIndex: slot,
		Mass: m.Mass, Params: m.Params, Tier: m.Tier, Off: off}
}

// categoryModule is the cargo category of spare modules.
const categoryModule = "module"

// Cargo is one cargo stack: an item kind, its per-unit mass and volume, and
// quantity. Mass contributes to total mass; the item key lets combat find
// ammunition to consume. A spare module is a stack of categoryModule whose item is its
// module key.
type Cargo struct {
	Item       string // item_types.key or module_types.key; "" for unkeyed stacks
	Name       string
	Category   string
	Tier       catalog.Tier // of a spare module
	UnitMass   int64
	UnitVolume int64
	Quantity   int64
}

// spareModule returns a stack of spare modules.
func spareModule(m catalog.Module, quantity int64) Cargo {
	return Cargo{Item: m.Key, Name: m.Name, Category: categoryModule, Tier: m.Tier,
		UnitMass: m.Mass, UnitVolume: m.Volume, Quantity: quantity}
}

// weaponSpec is one derived, ready-to-fire weapon: the combat-resolution inputs
// pulled out of a weapon module's params (see catalog.ModuleParams weapon block).
// Immutable per fitting; the live per-weapon cooldown lives on Object.
type weaponSpec struct {
	slot          slotRef // where the module sits, identifies the weapon
	name          string  // display name of the module
	class         string  // catalog.Cannon, Laser or Missile; "" = no strengths or weaknesses
	damage        float64
	weaponRange   float64 // max engagement distance (world units)
	cooldown      float64 // seconds between shots
	ammoItem      string  // cargo item consumed per shot ("" → no ammo required)
	ammoPerShot   int64
	energyPerShot float64
}

// slotRef names one slot of an object.
type slotRef struct {
	kind  string
	index int
}

func (m Module) slot() slotRef { return slotRef{m.SlotKind, m.SlotIndex} }

// builtinEnergy is the energy store every ship has without a battery. PLACEHOLDER.
const builtinEnergy = 300.0

// attrs are the attributes DERIVED from an object's class base + installed
// modules + cargo, cached on the object and recomputed on change (objects.md:
// "computed once, cached on change").
type attrs struct {
	totalMass       int64 // goes down with every shot (see consumeShot)
	thrust          float64
	maxSpeed        float64 // world units/s; 0 if no active thruster
	powerProduction float64
	powerDraw       float64 // of the running modules
	shieldCapacity  float64
	shieldRecharge  float64 // Σ recharge rate of the running shields (shield units/s)
	armour          float64 // Σ armour of the plates, undamaged
	energyCapacity  float64
	scanner         float64      // Σ sensor strength — drives interest management (perception)
	scanReach       float64      // factor on the range of manual scans, at least 1
	jammer          float64      // Σ jamming strength — shortens the range at which others detect it
	decoy           float64      // Σ decoy strength — weaker sensors get false scan details
	weapons         []weaponSpec // running weapons — combat resolution reads these
	thrusterActive  bool
	shieldActive    bool
	moduleRunning   []bool // index-aligned to Object.modules: false = switched off or cut
}

// spare is the power nothing uses. It fills the energy store.
func (a attrs) spare() float64 { return max(a.powerProduction-a.powerDraw, 0) }

// Power consumers in the order in which they are cut, see powerCut.
const (
	useWeapon = iota
	useJammer
	useSensor
	useThruster
	useShield
	useNothing // everything else, never cut
)

func powerUse(p catalog.ModuleParams) int {
	switch {
	case p.Damage > 0:
		return useWeapon
	case p.Jammer > 0 || p.Decoy > 0:
		return useJammer
	case p.Scanner > 0 || p.ScanReach > 0:
		return useSensor
	case p.Thrust > 0:
		return useThruster
	case p.ShieldCapacity > 0:
		return useShield
	}
	return useNothing
}

// powerCut is the overdraw cutoff (docs/power.md). No fitting that needs more power than
// it has can be made any more, but ships in older databases may have one. If the
// switched-on modules draw more than the generators make, whole groups are shut down in
// this order until the rest fits: weapons, jammers (with decoys), sensors, thrusters,
// shields. It returns the first group that stays on.
func powerCut(modules []Module) (firstOn int) {
	var production, draw float64
	var byUse [useNothing + 1]float64
	for _, m := range modules {
		if !m.Off {
			production += m.Params.PowerOutput
			draw += m.Params.PowerDraw
			byUse[powerUse(m.Params)] += m.Params.PowerDraw
		}
	}
	for draw > production && firstOn < useNothing {
		draw -= byUse[firstOn]
		firstOn++
	}
	return firstOn
}

// missingPower is how much more power the switched-on modules need than there is.
func missingPower(modules []Module) float64 {
	missing := 0.0
	for _, m := range modules {
		if !m.Off {
			missing += m.Params.PowerDraw - m.Params.PowerOutput
		}
	}
	return max(missing, 0)
}

// recompute derives o.attrs from its base mass + modules + cargo. Pure over those
// inputs (no I/O, no clock). Only running modules give anything; every module counts
// with its mass. Speed is Σthrust / totalMass; a heavier (laden) object is therefore
// slower than an empty one.
func (o *Object) recompute() {
	a := attrs{totalMass: o.baseMass, energyCapacity: builtinEnergy, scanReach: 1, moduleRunning: make([]bool, len(o.modules))}
	firstOn := powerCut(o.modules)
	for i, m := range o.modules {
		a.totalMass += m.Mass
		p := m.Params
		if m.Off || powerUse(p) < firstOn {
			continue
		}
		a.moduleRunning[i] = true
		a.powerProduction += p.PowerOutput
		a.powerDraw += p.PowerDraw
		a.thrust += p.Thrust
		a.shieldCapacity += p.ShieldCapacity
		a.shieldRecharge += p.RechargeRate
		a.armour += p.Armour
		a.energyCapacity += p.EnergyCapacity
		a.scanner += p.Scanner
		a.scanReach = max(a.scanReach, p.ScanReach) // a second scanner does not add to the first
		a.jammer += p.Jammer
		a.decoy += p.Decoy
		if p.Damage > 0 {
			a.weapons = append(a.weapons, weaponSpec{
				slot: m.slot(), name: m.Name, class: p.WeaponClass,
				damage: p.Damage, weaponRange: p.Range, cooldown: p.Cooldown,
				ammoItem: p.AmmoItem, ammoPerShot: p.AmmoPerShot, energyPerShot: p.EnergyPerShot,
			})
		}
	}
	for _, c := range o.cargo {
		a.totalMass += c.UnitMass * c.Quantity
	}
	a.thrusterActive = firstOn <= useThruster
	a.shieldActive = firstOn <= useShield
	a.maxSpeed = speedFor(a.thrust, a.totalMass)
	o.attrs = a
	o.infoRev++ // the readout is built from what is derived here (see InfoSince)
	// Live health/shield/armour/energy are current-value state on the object, not derived
	// caps: stamped on entry (stampFull) and changed by the tick and by refits.
}

// capacity is the volume of the hold: that of the class and of every fitted cargo bay.
// Bays count even while switched off. Otherwise a switch would leave cargo without a
// place to be.
func (o *Object) capacity() int64 {
	v := o.cargoCapacity
	for _, m := range o.modules {
		v += m.Params.CargoVolume
	}
	return v
}

// usedVolume is how much of the hold is taken.
func (o *Object) usedVolume() int64 {
	var v int64
	for _, c := range o.cargo {
		v += c.UnitVolume * c.Quantity
	}
	return v
}

func speedFor(thrust float64, mass int64) float64 {
	if mass <= 0 {
		return 0
	}
	return thrust / float64(mass)
}
