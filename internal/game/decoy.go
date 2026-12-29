package game

import (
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
// speed, power, shield and jammer stay true, because they can be measured from
// outside; so everything that causes them stays, too.
func (o *Object) falseSelf(rng *rand.Rand) *Object {
	name := shipNames[rng.IntN(len(shipNames))]
	for name == o.name || name == o.lastLie.name {
		name = shipNames[rng.IntN(len(shipNames))]
	}

	// Divide the real fitting into what stays and what is replaced.
	var inner, outer []Module // internal, external
	for _, m := range o.modules {
		switch {
		case m.Params.Decoy > 0:
		case m.SlotKind != "external":
			inner = append(inner, m)
		case measurable(m.Params):
			outer = append(outer, m)
		}
	}
	var choices []catalog.Module
	for _, m := range catalog.Modules {
		if m.SlotKind == "external" && !measurable(m.Params) && m.Params.Decoy == 0 {
			choices = append(choices, m)
		}
	}
	slots := externalSlots(o.slots)

	// The hold must not be fuller than believable. Real ones can be overfull.
	maxVolume := max(o.cargoCapacity, o.hold().UsedVolume)

	build := func(added int, fill func(mass int64, armed bool) ([]Cargo, bool)) (*Object, bool) {
		fitting := slices.Clone(outer)
		for range added {
			m := choices[rng.IntN(len(choices))]
			fitting = append(fitting, Module{Key: m.Key, Name: m.Name, SizeClass: m.SizeClass, SlotKind: m.SlotKind, Mass: m.Mass, Params: m.Params})
		}
		rng.Shuffle(len(fitting), func(i, j int) { fitting[i], fitting[j] = fitting[j], fitting[i] })
		armed := false
		for i := range fitting {
			// Numbered without a gap, like real fittings: a free slot in the middle
			// would show where the decoy is.
			fitting[i].SlotIndex = i
			if i < len(slots) && !fits(fitting[i].SizeClass, slots[i]) {
				return nil, false
			}
		}
		fake := &Object{
			name: name, typeKey: o.typeKey, baseMass: o.baseMass, slots: o.slots, cargoCapacity: o.cargoCapacity,
			modules: append(slices.Clone(inner), fitting...),
		}
		for _, m := range fake.modules {
			armed = armed || m.Params.AmmoItem != ""
		}
		if o.shotMass() > 0 && !armed {
			return nil, false // it has been firing, and its hull strength shows that
		}
		fake.recompute()
		cargo, ok := fill(o.attrs.totalMass-fake.attrs.totalMass, armed)
		if !ok {
			return nil, false
		}
		fake.cargo = cargo
		fake.recompute()
		return fake, fake.looksLike(o)
	}

	room := max(len(slots)-len(outer), 0)
	if len(choices) == 0 {
		room = 0
	}
	for attempt := range decoyAttempts {
		fake, ok := build(rng.IntN(room+1), func(mass int64, armed bool) ([]Cargo, bool) {
			if attempt >= decoyAttempts/2 {
				// A small hold that is nearly full leaves few ways to fill it. Then a
				// weapon without ammunition or a slightly overfull hold has to do.
				return falseCargo(rng, mass, maxVolume+maxVolume/4+10, false)
			}
			return falseCargo(rng, mass, maxVolume, armed)
		})
		if ok && detailsKey(fake.cargo, nil) != detailsKey(o.cargo, nil) &&
			detailsKey(fake.cargo, fake.modules) != o.lastLie.details {
			return fake
		}
	}
	// No believable hold for this mass. A dull or overfull one still adds up.
	for added := room; added >= 0; added-- {
		if fake, ok := build(added, densestCargo); ok {
			return fake
		}
	}
	// Only a ship that has fired and has nowhere to show a weapon gets here.
	fake := &Object{
		name: name, typeKey: o.typeKey, baseMass: o.baseMass, slots: o.slots, cargoCapacity: o.cargoCapacity,
		modules: append(slices.Clone(inner), outer...),
	}
	for i := range outer {
		fake.modules[len(inner)+i].SlotIndex = i
	}
	fake.recompute()
	fake.cargo, _ = densestCargo(o.attrs.totalMass-fake.attrs.totalMass, false)
	fake.recompute()
	return fake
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
		a.jammer == b.jammer && a.decoy == 0
}

// externalSlots lists the size of each external slot of a hull, by slot index.
func externalSlots(slots []catalog.Slot) []string {
	var out []string
	for _, s := range slots {
		if s.Kind == "external" {
			for range s.Count {
				out = append(out, s.Size)
			}
		}
	}
	return out
}

// fits reports whether a module of the given size goes into a slot of the given size.
func fits(module, slot string) bool {
	const order = "SNBHM"
	return strings.Index(order, module) <= strings.Index(order, slot)
}

// detailsKey describes a hold and a fitting, to tell two lies apart.
func detailsKey(cargo []Cargo, modules []Module) string {
	quantity := map[string]int64{}
	for _, c := range cargo {
		quantity[c.Item] += c.Quantity
	}
	var parts []string
	for _, it := range catalog.Items {
		parts = append(parts, it.Key+"="+strconv.FormatInt(quantity[it.Key], 10))
	}
	var keys []string
	for _, m := range modules {
		keys = append(keys, m.Key)
	}
	slices.Sort(keys)
	return strings.Join(append(parts, keys...), " ")
}

func cargoOf(it catalog.Item, quantity int64) Cargo {
	return Cargo{Item: it.Key, Name: it.Name, UnitMass: it.Mass, UnitVolume: it.Volume, Quantity: quantity}
}

// falseCargo makes up a hold of exactly the given mass that takes at most maxVolume.
// An armed ship carries ammunition. The quantities are as round as the mass allows,
// since real ones usually are.
func falseCargo(rng *rand.Rand, mass, maxVolume int64, armed bool) ([]Cargo, bool) {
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
			items = items[:1+rng.IntN(3)]
			if armed && !slices.ContainsFunc(items, func(it catalog.Item) bool { return it.Category == "ammunition" }) {
				continue
			}
			var cargo []Cargo
			rest, volume := mass, int64(0)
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
			if rest == 0 && len(cargo) == len(items) && volume <= maxVolume {
				rng.Shuffle(len(cargo), func(i, j int) { cargo[i], cargo[j] = cargo[j], cargo[i] })
				return cargo, true
			}
		}
	}
	return nil, false
}

// densestCargo fills the mass with the item that takes the least room, and the rest
// with one that weighs 1 per unit.
func densestCargo(mass int64, _ bool) ([]Cargo, bool) {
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
