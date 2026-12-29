package game

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// Decoy jammers: a manual scan by a sensor weaker than the decoy gets false details
// (docs/sensors.md). The lie is a second Object with another fitting and hold, which
// goes through the same derivation and readout as a real one. So the parts of an
// answer agree with each other by construction, and what can be checked from outside
// is compared with the truth before the lie is told.

// shipNames are neutral PLACEHOLDER names, for lies and for ships nobody has named.
// Both draw from one list: a list only lies used would give them away.
var shipNames = []string{
	"Alder", "Amber", "Anchor", "Aspen", "Beacon", "Birch", "Boulder", "Breeze", "Canyon", "Cedar",
	"Cinder", "Cobalt", "Comet", "Copper", "Coral", "Delta", "Dune", "Ember", "Falcon", "Fern",
	"Flint", "Frost", "Garnet", "Glacier", "Granite", "Harbor", "Hazel", "Heron", "Horizon", "Indigo",
	"Ivory", "Jasper", "Juniper", "Kestrel", "Lantern", "Larch", "Maple", "Marble", "Meadow", "Meridian",
	"Nimbus", "Onyx", "Opal", "Osprey", "Pebble", "Pine", "Quartz", "Raven", "Ridge", "River",
	"Rowan", "Sable", "Sierra", "Slate", "Sparrow", "Summit", "Tundra", "Vesper", "Willow", "Zephyr",
}

// lie is what the last false scan of an object said, so the next one says something
// else.
type lie struct {
	name    string
	details string // see detailsKey
}

// fools reports whether o's decoy deceives a scan by observer.
func (o *Object) fools(observer *Object) bool {
	return observer.attrs.scanner < o.attrs.decoy
}

// decoyAttempts bounds the search for a believable lie. Nearly always one of the
// first few fits.
const decoyAttempts = 40

// falseSelf makes up another fitting and hold for o and returns it as an object. Mass,
// speed, power, shield, armour and jammer stay true, because they can be measured from
// outside; so everything that causes them stays, too. That is every internal module, and
// solar panels and jammers outside. The other external modules are replaced by a set that
// draws the same power.
func (o *Object) falseSelf(rng *rand.Rand) *Object {
	name := shipNames[rng.IntN(len(shipNames))]
	for name == o.name || name == o.lastLie.name {
		name = shipNames[rng.IntN(len(shipNames))]
	}

	// Divide the real fitting into what stays and what is replaced.
	var stays []Module
	var draw float64                        // of the replaced modules that run
	loose := o.attrs.totalMass - o.baseMass // mass of what is made up: replaced modules and hold
	idle, taken := 0, 0                     // replaced modules that do not run; external slots that stay
	for i, m := range o.modules {
		switch {
		case m.SlotKind != "external":
			stays = append(stays, m)
			loose -= m.Mass
		case measurable(m.Params):
			stays = append(stays, m)
			loose -= m.Mass
			taken++
		case o.attrs.moduleRunning[i]:
			draw += m.Params.PowerDraw
		default:
			idle++
		}
	}
	slots := slotSizes(o.slots, "external")
	room := max(len(slots)-taken, 0)
	sets := slices.DeleteFunc(replacements(draw, room), func(set []catalog.Module) bool {
		mass := int64(0)
		for _, m := range set {
			mass += m.Mass
		}
		return mass > loose
	})

	// build assembles a lie. fill makes up a hold of the given mass.
	build := func(added []catalog.Module, off int, fill func(mass int64, ammo []string) ([]Cargo, bool)) (*Object, bool) {
		fake := &Object{name: name, typeKey: o.typeKey, baseMass: o.baseMass, slots: o.slots, cargoCapacity: o.cargoCapacity}
		var outer []Module
		for _, m := range stays {
			if m.SlotKind == "external" {
				outer = append(outer, m)
			} else {
				fake.modules = append(fake.modules, m)
			}
		}
		var ammo []string
		for i, m := range added {
			outer = append(outer, moduleOf(m, 0, i >= len(added)-off))
			if item := m.Params.AmmoItem; item != "" && !slices.Contains(ammo, item) {
				ammo = append(ammo, item)
			}
		}
		rng.Shuffle(len(outer), func(i, j int) { outer[i], outer[j] = outer[j], outer[i] })
		for i := range outer {
			// Numbered without a gap: a free slot in the middle could show where the decoy is.
			outer[i].SlotIndex = i
			if i < len(slots) && !catalog.Fits(outer[i].SizeClass, slots[i]) {
				return nil, false
			}
		}
		fake.modules = append(fake.modules, outer...)
		fake.recompute()
		cargo, ok := fill(o.attrs.totalMass-fake.attrs.totalMass, ammo)
		if !ok {
			return nil, false
		}
		fake.cargo = cargo
		fake.recompute()
		return fake, fake.looksLike(o)
	}

	// The hold must not be fuller than believable. Real ones can be overfull.
	maxVolume := max(o.capacity(), o.usedVolume())
	for attempt := range decoyAttempts {
		if len(sets) == 0 {
			break
		}
		added := pickSet(rng, sets)
		off := 0
		if free := min(idle, room-len(added)); free > 0 {
			off = rng.IntN(free + 1)
			for range off {
				added = append(added, pickModule(rng, stageProps))
			}
		}
		fake, ok := build(added, off, func(mass int64, ammo []string) ([]Cargo, bool) {
			if attempt >= decoyAttempts/2 {
				// A small hold that is nearly full leaves few ways to fill it. Then a
				// weapon without ammunition or a slightly overfull hold has to do.
				return falseCargo(rng, mass, maxVolume+maxVolume/4+10, nil)
			}
			return falseCargo(rng, mass, maxVolume, ammo)
		})
		if ok && detailsKey(fake.cargo, nil) != detailsKey(o.cargo, nil) &&
			detailsKey(fake.cargo, fake.modules) != o.lastLie.details {
			return fake
		}
	}
	// No believable hold for this mass. A dull or overfull one still adds up.
	for _, i := range rng.Perm(len(sets)) {
		if fake, ok := build(sets[i], 0, densestCargo); ok {
			return fake
		}
	}
	// Nothing draws the same power. It cannot happen with modules from the catalog (see
	// TestDecoyCanAlwaysBeReplaced); if it does, the power draw is what gives it away.
	fake, _ := build(nil, 0, densestCargo)
	return fake
}

// stageProps are the modules a lie can add: external ones nobody can check.
var stageProps = func() (out []catalog.Module) {
	for _, m := range catalog.Modules {
		if m.SlotKind == "external" && !measurable(m.Params) && m.Params.Decoy == 0 {
			out = append(out, m)
		}
	}
	return out
}()

// replacements lists every set of at most room stage props that draws exactly the given
// power.
func replacements(draw float64, room int) (sets [][]catalog.Module) {
	var add func(set []catalog.Module, from int, left float64)
	add = func(set []catalog.Module, from int, left float64) {
		if left == 0 {
			sets = append(sets, slices.Clone(set))
		}
		if left <= 0 || len(set) == room {
			return
		}
		for i := from; i < len(stageProps); i++ {
			add(append(set, stageProps[i]), i, left-stageProps[i].Params.PowerDraw)
		}
	}
	add(nil, 0, draw)
	return sets
}

// tierWeight is how often a lie uses a module of a tier: about as often as they are
// found on real ships.
func tierWeight(t catalog.Tier) int {
	switch t {
	case catalog.TierCommon:
		return 9
	case catalog.TierAdvanced:
		return 3
	}
	return 1
}

func pickModule(rng *rand.Rand, from []catalog.Module) catalog.Module {
	return pickWeighted(rng, from, func(m catalog.Module) int { return tierWeight(m.Tier) })
}

func pickSet(rng *rand.Rand, sets [][]catalog.Module) []catalog.Module {
	return slices.Clone(pickWeighted(rng, sets, func(set []catalog.Module) int {
		weight := 1
		for _, m := range set {
			weight *= tierWeight(m.Tier)
		}
		return weight
	}))
}

func pickWeighted[T any](rng *rand.Rand, from []T, weight func(T) int) T {
	total := 0
	for _, v := range from {
		total += weight(v)
	}
	n := rng.IntN(total)
	for _, v := range from {
		if n -= weight(v); n < 0 {
			return v
		}
	}
	return from[len(from)-1]
}

// measurable reports whether a module changes something that shows from outside: the
// power, thrust and shield figures, or the distance at which the ship is detected.
func measurable(p catalog.ModuleParams) bool {
	return p.PowerOutput > 0 || p.Thrust > 0 || p.ShieldCapacity > 0 || p.Jammer > 0
}

// looksLike reports whether everything that must stay true is the same on both.
func (o *Object) looksLike(real *Object) bool {
	a, b := o.attrs, real.attrs
	return a.totalMass == b.totalMass && a.maxSpeed == b.maxSpeed &&
		a.powerProduction == b.powerProduction && a.powerDraw == b.powerDraw &&
		a.shieldCapacity == b.shieldCapacity && a.shieldRecharge == b.shieldRecharge &&
		a.armour == b.armour && a.jammer == b.jammer && a.decoy == 0
}

// detailsKey describes a hold and a fitting, to tell two lies apart.
func detailsKey(cargo []Cargo, modules []Module) string {
	quantity := map[string]int64{}
	for _, c := range cargo {
		quantity[c.Item] += c.Quantity
	}
	var parts, keys []string
	for item, n := range quantity {
		if n > 0 {
			parts = append(parts, item+"="+strconv.FormatInt(n, 10))
		}
	}
	for _, m := range modules {
		keys = append(keys, m.Key)
	}
	slices.Sort(parts)
	slices.Sort(keys)
	return strings.Join(append(parts, keys...), " ")
}

func cargoOf(it catalog.Item, quantity int64) Cargo {
	return Cargo{Item: it.Key, Name: it.Name, Category: it.Category, UnitMass: it.Mass, UnitVolume: it.Volume, Quantity: quantity}
}

// spareShare is how many false holds contain a spare module: one in this many.
const spareShare = 3

// falseSpares are the modules a false hold can contain: a lie should not make anybody
// think of decoys.
var falseSpares = slices.DeleteFunc(slices.Clone(catalog.Modules), func(m catalog.Module) bool { return m.Params.Decoy > 0 })

// itemDensity is the mass per volume that a mixed load of items easily reaches.
const itemDensity = 2

// falseCargo makes up a hold of exactly the given mass that takes at most maxVolume. It
// contains every item of ammo, for the weapons the lie shows, and sometimes spare
// modules: one now and then, more if the mass is too much for items alone, which only a
// hold with modules in it can reach. The quantities are as round as the mass allows, since real ones usually are.
func falseCargo(rng *rand.Rand, mass, maxVolume int64, ammo []string) ([]Cargo, bool) {
	if mass < 0 {
		return nil, false
	}
	if mass == 0 {
		return nil, true
	}
	for _, step := range []int64{50, 10, 5, 1} {
		for range 20 {
			items := slices.Clone(catalog.Items)
			rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
			slices.SortStableFunc(items, func(a, b catalog.Item) int { // ammunition first
				return cmp.Compare(btoi(slices.Contains(ammo, b.Key)), btoi(slices.Contains(ammo, a.Key)))
			})
			items = items[:max(len(ammo), 1+rng.IntN(3))]
			rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })

			var cargo []Cargo
			rest, volume := mass, int64(0)
			spares := btoi(rng.IntN(spareShare) == 0)
			for tries := 0; tries < 30 && (spares > 0 || rest > itemDensity*(maxVolume-volume)); tries++ {
				m := pickModule(rng, falseSpares)
				room := maxVolume - volume
				known := slices.ContainsFunc(cargo, func(c Cargo) bool { return c.Item == m.Key })
				if known || m.Mass >= rest || m.Volume > room {
					continue
				}
				n := int64(1)
				if rest > itemDensity*room { // only what is dense enough helps, and several of it
					if m.Mass*room < rest*m.Volume {
						continue
					}
					n += rng.Int64N(min((rest-1)/m.Mass, room/m.Volume, 4))
				}
				cargo = append(cargo, spareModule(m, n))
				rest, volume = rest-n*m.Mass, volume+n*m.Volume
				spares = 0
			}
			full := len(cargo) + len(items)
			for i, it := range items {
				most := rest / it.Mass
				quantity := most
				if i < len(items)-1 {
					quantity = rng.Int64N(most+1) / step * step
				}
				if quantity == 0 || quantity%step != 0 {
					break
				}
				rest -= quantity * it.Mass
				volume += quantity * it.Volume
				cargo = append(cargo, cargoOf(it, quantity))
			}
			if rest == 0 && len(cargo) == full && volume <= maxVolume {
				rng.Shuffle(len(cargo), func(i, j int) { cargo[i], cargo[j] = cargo[j], cargo[i] })
				return cargo, true
			}
		}
	}
	return nil, false
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// densestCargo fills the mass with the item that takes the least room, and the rest
// with one that weighs 1 per unit.
func densestCargo(mass int64, _ []string) ([]Cargo, bool) {
	if mass < 0 {
		return nil, false
	}
	var dense, light catalog.Item
	for _, it := range catalog.Items {
		if dense.Key == "" || it.Mass*dense.Volume > dense.Mass*it.Volume {
			dense = it
		}
		if it.Mass == 1 {
			light = it
		}
	}
	var cargo []Cargo
	if n := mass / dense.Mass; n > 0 {
		cargo = append(cargo, cargoOf(dense, n))
	}
	if n := mass % dense.Mass; n > 0 {
		cargo = append(cargo, cargoOf(light, n))
	}
	return cargo, true
}
