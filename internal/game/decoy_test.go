package game

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// massOf adds up the parts a readout shows, plus the hull.
func massOf(hull int64, info ObjectInfo) int64 {
	sum := hull
	for _, m := range info.Modules {
		sum += m.Mass
	}
	for _, c := range info.Cargo {
		sum += c.UnitMass * c.Quantity
	}
	return sum
}

var errDecoyShows = errors.New("the decoy shows")

// checkReadout checks a complete readout the way a suspicious player would: with the
// public catalog and a calculator, knowing nothing about the ship.
func checkReadout(info ObjectInfo) error {
	class, ok := catalog.ClassByKey(info.TypeKey)
	if !ok {
		return fmt.Errorf("unknown class %q", info.TypeKey)
	}
	if sum := massOf(class.BaseMass, info); float64(sum) != info.Mass {
		return fmt.Errorf("mass %v, parts add up to %d", info.Mass, sum)
	}
	effects := map[string]float64{}
	var weapons []WeaponInfo
	used := map[string]map[int]bool{"internal": {}, "external": {}}
	for _, m := range info.Modules {
		known, ok := catalog.ModuleByKey(m.Key)
		if !ok || known.Name != m.Name || known.Mass != m.Mass || known.SlotKind != m.SlotKind || known.SizeClass != m.SizeClass {
			return fmt.Errorf("module %+v is not as in the catalog", m)
		}
		if !reflect.DeepEqual(m.Effects, moduleEffects(known.Params)) {
			return fmt.Errorf("module %s has effects %v", m.Key, m.Effects)
		}
		if used[m.SlotKind][m.SlotIndex] {
			return fmt.Errorf("slot %s %d used twice", m.SlotKind, m.SlotIndex)
		}
		used[m.SlotKind][m.SlotIndex] = true
		for _, e := range m.Effects {
			if e.Key == "decoy" {
				return errDecoyShows
			}
			if e.Key == "power_draw" && known.Params.Thrust == 0 && known.Params.ShieldCapacity == 0 {
				continue // not in the power budget, see recompute
			}
			if m.Running {
				effects[e.Key] += e.Value
			}
		}
		if p := known.Params; p.Damage > 0 {
			weapons = append(weapons, WeaponInfo{known.Name, p.Damage, p.Range, p.Cooldown, p.AmmoItem})
		}
	}
	for _, s := range class.Slots {
		for i := range used[s.Kind] {
			if i < 0 || i >= s.Count {
				return fmt.Errorf("slot %s %d does not exist", s.Kind, i)
			}
		}
		for i := range len(used[s.Kind]) {
			if !used[s.Kind][i] {
				return fmt.Errorf("gap at slot %s %d", s.Kind, i)
			}
		}
	}
	for key, value := range map[string]float64{
		"power_output": info.PowerProduction, "power_draw": info.PowerDraw,
		"shield_capacity": info.ShieldCapacity, "shield_recharge": info.ShieldRecharge,
		"scanner": info.Scanner, "jammer": info.Jammer,
	} {
		if effects[key] != value {
			return fmt.Errorf("%s is %v, modules add up to %v", key, value, effects[key])
		}
	}
	if info.MaxSpeed != effects["thrust"]/info.Mass {
		return fmt.Errorf("speed %v, want %v", info.MaxSpeed, effects["thrust"]/info.Mass)
	}
	if info.SensorRange != 10000*min(0.4+0.6/100*info.Scanner, 2) {
		return fmt.Errorf("sensor range %v with sensors of %v", info.SensorRange, info.Scanner)
	}
	if !reflect.DeepEqual(info.Weapons, weapons) {
		return fmt.Errorf("weapons %v, modules say %v", info.Weapons, weapons)
	}
	volume, items := int64(0), map[string]bool{}
	for _, c := range info.Cargo {
		known, ok := catalog.ItemByKey(c.Item)
		if !ok || known.Name != c.Name || known.Mass != c.UnitMass || known.Volume != c.UnitVolume || c.Quantity <= 0 || items[c.Item] {
			return fmt.Errorf("cargo stack %+v", c)
		}
		items[c.Item] = true
		volume += c.UnitVolume * c.Quantity
	}
	if volume != info.CargoUsedVolume || info.CargoCapacityVolume != class.BaseCargoVolume {
		return fmt.Errorf("hold %d of %d, stacks add up to %d", info.CargoUsedVolume, info.CargoCapacityVolume, volume)
	}
	if info.Name == "" {
		return fmt.Errorf("no name")
	}
	return nil
}

// ship fits a class from the catalog, as the seed does.
func ship(t *testing.T, class string, modules []string, cargo map[string]int64) *Object {
	t.Helper()
	c, ok := catalog.ClassByKey(class)
	if !ok {
		t.Fatalf("no class %q", class)
	}
	o := &Object{name: "The Real Name", typeKey: class, baseMass: c.BaseMass, slots: c.Slots, cargoCapacity: c.BaseCargoVolume}
	next := map[string]int{}
	for _, key := range modules {
		m, ok := catalog.ModuleByKey(key)
		if !ok {
			t.Fatalf("no module %q", key)
		}
		o.modules = append(o.modules, Module{Key: m.Key, Name: m.Name, SizeClass: m.SizeClass,
			SlotKind: m.SlotKind, SlotIndex: next[m.SlotKind], Mass: m.Mass, Params: m.Params})
		next[m.SlotKind]++
	}
	for _, it := range catalog.Items {
		if n := cargo[it.Key]; n > 0 {
			o.cargo = append(o.cargo, cargoOf(it, n))
		}
	}
	o.recompute()
	o.stampFull()
	return o
}

// TestFalseScansAddUp lets many ships of every class be scanned twice through their
// decoy and checks that no answer contradicts itself or what is visible anyway.
func TestFalseScansAddUp(t *testing.T) {
	const seeds = 3000
	for _, class := range []string{"skiff", "corvette", "hauler", "cruiser", "station"} {
		c, _ := catalog.ClassByKey(class)
		t.Run(class, func(t *testing.T) {
			t.Parallel()
			overfull := 0
			for seed := range uint64(seeds) {
				rng := rand.New(rand.NewPCG(seed, 7))
				// A random fitting: the decoy somewhere among the external modules.
				inner, outer := 0, 0
				for _, s := range c.Slots {
					if s.Kind == "internal" {
						inner = s.Count
					} else {
						outer = s.Count
					}
				}
				var modules []string
				for range rng.IntN(inner + 1) {
					modules = append(modules, []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion"}[rng.IntN(3)])
				}
				externals := []string{"jammer_decoy"}
				for range rng.IntN(outer) {
					externals = append(externals, []string{"turret_basic", "sensor_basic", "jammer_basic"}[rng.IntN(3)])
				}
				rng.Shuffle(len(externals), func(i, j int) { externals[i], externals[j] = externals[j], externals[i] })
				modules = append(modules, externals...)
				cargo := map[string]int64{}
				for _, it := range catalog.Items {
					if rng.IntN(2) == 0 {
						cargo[it.Key] = rng.Int64N(c.BaseCargoVolume/it.Volume/2 + 1)
					}
				}
				target := ship(t, class, modules, cargo)
				if weapons := target.attrs.weapons; len(weapons) > 0 && rng.IntN(2) == 0 {
					target.cooldowns = make([]float64, len(weapons))
					for range rng.IntN(20) {
						target.consumeAmmo(weapons[0])
					}
				}
				w := New()
				w.decoyRNG = rng
				target.ID, target.x = 2, 1000
				w.objects[1], w.objects[2] = fit(1000, []Module{sensorModule(t)}, nil), target
				if target.attrs.jammer > 100 {
					target.x = 100
				}

				truth := target.info()
				if err := checkReadout(truth); err != errDecoyShows {
					t.Fatalf("seed %d: the check does not even accept the truth: %v", seed, err)
				}
				first, second := w.Scan(1, 2), w.Scan(1, 2)
				for _, r := range []ScanReport{first, second} {
					if r.Level != ScanFull {
						t.Fatalf("seed %d: scan level %d", seed, r.Level)
					}
					if err := checkReadout(r.Info); err != nil {
						t.Fatalf("seed %d: %v\ntruth %+v\nlie   %+v", seed, err, truth, r.Info)
					}
					// What can be checked from outside is true.
					i := r.Info
					if i.TypeKey != truth.TypeKey || i.Mass != truth.Mass || i.MaxSpeed != truth.MaxSpeed ||
						i.PowerProduction != truth.PowerProduction || i.PowerDraw != truth.PowerDraw ||
						i.ShieldCapacity != truth.ShieldCapacity || i.ShieldRecharge != truth.ShieldRecharge ||
						i.Jammer != truth.Jammer || !reflect.DeepEqual(i.Slots, truth.Slots) || r.Stats != target.combatStats() {
						t.Fatalf("seed %d: a measurable value is false\ntruth %+v\nlie   %+v", seed, truth, i)
					}
					internal := func(i ObjectInfo) (out []ModuleInfo) {
						for _, m := range i.Modules {
							if m.SlotKind == "internal" {
								out = append(out, m)
							}
						}
						return out
					}
					if !reflect.DeepEqual(internal(i), internal(truth)) {
						t.Fatalf("seed %d: internal modules are false", seed)
					}
					if i.Name == truth.Name || reflect.DeepEqual(i.Cargo, truth.Cargo) && len(i.Cargo) > 0 {
						t.Fatalf("seed %d: the lie tells the truth: %+v", seed, i)
					}
					if limit := max(i.CargoCapacityVolume, truth.CargoUsedVolume); i.CargoUsedVolume > limit+limit/4+10 {
						overfull++
					}
				}
				if first.Info.Name == second.Info.Name {
					t.Fatalf("seed %d: the same name twice", seed)
				}
				if reflect.DeepEqual(first.Info.Cargo, second.Info.Cargo) && slices.Equal(moduleKeys(first.Info), moduleKeys(second.Info)) {
					t.Fatalf("seed %d: the same details twice\ntruth %+v\nlie   %+v", seed, truth, first.Info)
				}
			}
			if overfull > 2*seeds/1000 {
				t.Errorf("%d of %d lies show an unbelievably full hold", overfull, 2*seeds)
			}
		})
	}
}

// TestDecoyOnlyFoolsWeakerSensors also covers the levels: BASIC has a false name but
// true caps, and a silhouette contains nothing to lie about.
func TestDecoyOnlyFoolsWeakerSensors(t *testing.T) {
	w := New()
	target := ship(t, "hauler", []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion", "jammer_decoy"},
		map[string]int64{"hydrogen": 500, "iron_ore": 1000})
	target.ID = 2
	w.objects[2] = target
	scanFrom := func(sensors int, share float64) ScanReport {
		var modules []Module
		for range sensors {
			modules = append(modules, sensorModule(t))
		}
		o := fit(1000, modules, nil)
		w.objects[1] = o
		_, detection, _ := o.detects(target)
		o.x = detection * share
		return w.Scan(1, 2)
	}
	truth := target.info()
	if r := scanFrom(2, 0.1); !reflect.DeepEqual(r.Info, truth) {
		t.Errorf("a stronger sensor should see the truth, decoy included, got %+v", r.Info)
	}
	if r := scanFrom(1, 0.1); r.Info.Name == truth.Name || reflect.DeepEqual(r.Info.Modules, truth.Modules) {
		t.Errorf("a weaker sensor saw the truth: %+v", r.Info)
	}
	if r := scanFrom(1, 0.5); r.Level != ScanBasic || r.Info.Name == truth.Name || r.Info.Name == "" ||
		r.Info.Mass != truth.Mass || r.Info.Modules != nil {
		t.Errorf("BASIC through a decoy: %+v", r)
	}
	if r := scanFrom(1, 0.9); r.Level != ScanSilhouette || !reflect.DeepEqual(r.Info, gateInfo(truth, ScanSilhouette)) || r.Stats != (CombatStats{}) {
		t.Errorf("SILHOUETTE through a decoy: %+v", r)
	}
	if own := w.Scan(2, 2); !reflect.DeepEqual(own.Info, truth) {
		t.Errorf("the owner must see the truth")
	}
}
