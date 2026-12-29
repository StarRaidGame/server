package game

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

func mustModule(key string) catalog.Module {
	m, ok := catalog.ModuleByKey(key)
	if !ok {
		panic("no module " + key)
	}
	return m
}

// wish turns a list of keys into a wanted fitting, in the next free slot of their kind.
func wish(keys ...string) (out []WantedModule) {
	next := map[string]uint32{}
	for _, k := range keys {
		kind := mustModule(k).SlotKind
		out = append(out, WantedModule{SlotKind: kind, SlotIndex: next[kind], Key: k})
		next[kind]++
	}
	return out
}

var plain = []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion", "armour_plates_common_n", "turret_basic", "sensor_basic"}

// harbour is a skiff next to a station.
func harbour(t *testing.T) (*World, *Object) {
	t.Helper()
	w := New()
	w.SetRNG(func() float64 { return 0 })
	o := warship("skiff", plain)
	o.ID = 1
	station := warship("station", nil)
	station.ID, station.x = 9, 2000
	w.objects[1], w.objects[9] = o, station
	return w, o
}

// apply fails the test if the object is gone.
func apply(t *testing.T, w *World, modules []WantedModule, stored []StoredModule, preview bool) FittingOutcome {
	t.Helper()
	out, ok := w.ApplyFitting(1, modules, stored, preview)
	if !ok {
		t.Fatal("the object is gone")
	}
	return out
}

func problemKinds(out FittingOutcome) (kinds []FittingProblemKind) {
	for _, p := range out.Problems {
		kinds = append(kinds, p.Kind)
	}
	return kinds
}

func TestApplyFitting(t *testing.T) {
	w, o := harbour(t)
	before := o.info()
	next := wish("gen_hydrogen_basic", "gen_hydrogen_basic", "fast_shield_common_n", "sprint_thruster_common_n", "laser_advanced_n", "sensor_basic")
	stored := []StoredModule{{"shield_basic", 1}, {"turret_basic", 1}}

	preview := apply(t, w, next, stored, true)
	if preview.Applied || len(preview.Problems) != 0 || !reflect.DeepEqual(o.info(), before) {
		t.Fatalf("a preview changed something: %+v", preview)
	}
	applied := apply(t, w, next, stored, false)
	if !applied.Applied || len(applied.Problems) != 0 {
		t.Fatalf("not applied: %+v", applied)
	}
	if !reflect.DeepEqual(preview.Info, applied.Info) || !reflect.DeepEqual(*applied.Info, o.info()) {
		t.Fatalf("preview, result and ship differ:\n%+v\n%+v\n%+v", preview.Info, applied.Info, o.info())
	}
	if err := checkReadout(o.withName("x")); err != nil {
		t.Fatalf("the new ship does not add up: %v", err)
	}
	if hold := o.hold(); len(hold.Cargo) != 3 || hold.Cargo[1].Category != "module" || hold.Cargo[1].Tier != catalog.TierCommon ||
		hold.UsedVolume != 180+40+30 {
		t.Fatalf("hold %+v", hold)
	}
	// What is not listed is gone, and so are the spare modules.
	if out := apply(t, w, nil, nil, false); !out.Applied || len(o.modules) != 0 || len(o.cargo) != 1 || o.shield != 0 || o.armour != 0 {
		t.Fatalf("empty fitting: %+v, %+v", out, o)
	}
}

// withName is the readout of o under some name, for checkReadout.
func (o *Object) withName(name string) ObjectInfo {
	i := o.info()
	i.Name = name
	return i
}

// TestFittingProblems: each problem, where it is reported, and whether the ship is shown.
func TestFittingProblems(t *testing.T) {
	at := func(kind string, index uint32, key string) []WantedModule {
		return []WantedModule{{kind, index, key, false}}
	}
	reactor := "nuclear_reactor_common_b"
	for _, tc := range []struct {
		name     string
		modules  []WantedModule
		stored   []StoredModule
		want     FittingProblem // the first one
		possible bool
	}{
		{"too much power", wish("gen_hydrogen_basic", "sprint_thruster_common_n", "shield_basic"), nil, FittingProblem{ProblemPower, true, "", 0, 5}, true},
		{"too much cargo", wish(plain...), []StoredModule{{"shield_basic", 4}}, FittingProblem{ProblemHold, true, "", 0, 40}, true},
		{"too large", at("internal", 1, reactor), nil, FittingProblem{ProblemSlotTooSmall, true, "internal", 1, 0}, false},
		{"wrong kind", at("external", 1, "shield_basic"), nil, FittingProblem{ProblemWrongSlot, true, "external", 1, 0}, false},
		{"other wrong kind", at("internal", 0, "turret_basic"), nil, FittingProblem{ProblemWrongSlot, true, "internal", 0, 0}, false},
		{"unknown module", at("internal", 0, "bfg"), nil, FittingProblem{ProblemInvalid, true, "internal", 0, 0}, false},
		{"no such slot", at("internal", 4, "shield_basic"), nil, FittingProblem{ProblemInvalid, true, "internal", 4, 0}, false},
		{"huge slot", at("internal", math.MaxUint32, "shield_basic"), nil, FittingProblem{ProblemInvalid, true, "internal", math.MaxUint32, 0}, false},
		{"unknown kind of slot", at("sideways", 0, "shield_basic"), nil, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"slot used twice", append(at("internal", 0, "shield_basic"), at("internal", 0, "thruster_ion")...), nil, FittingProblem{ProblemInvalid, true, "internal", 0, 0}, false},
		{"unknown spare module", nil, []StoredModule{{"bfg", 1}}, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"item as spare module", nil, []StoredModule{{"ammunition", 1}}, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"negative quantity", nil, []StoredModule{{"shield_basic", -1}}, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"smallest quantity", nil, []StoredModule{{"shield_basic", math.MinInt64}}, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"huge quantity", nil, []StoredModule{{"shield_basic", math.MaxInt64}}, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"huge list", make([]WantedModule, 100_000), nil, FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"huge list of spare modules", nil, make([]StoredModule, 100_000), FittingProblem{ProblemInvalid, true, "", 0, 0}, false},
		{"largest allowed", nil, slices.Repeat([]StoredModule{{"armour_plates_common_h", maxStoredQuantity}}, maxStoredStacks),
			FittingProblem{ProblemHold, true, "", 0, 720*maxStoredQuantity*maxStoredStacks + 180 - 300}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, o := harbour(t)
			before := o.info()
			for _, preview := range []bool{true, false} {
				out := apply(t, w, tc.modules, tc.stored, preview)
				if out.Applied || len(out.Problems) == 0 || (out.Info != nil) != tc.possible {
					t.Fatalf("got %+v", out)
				}
				got := out.Problems[0]
				if math.Abs(got.Amount-tc.want.Amount) < 1e-9 {
					got.Amount = tc.want.Amount
				}
				if got != tc.want {
					t.Errorf("want %+v, got %+v", tc.want, got)
				}
				if !reflect.DeepEqual(o.info(), before) {
					t.Fatalf("a refused fitting changed the ship")
				}
			}
		})
	}
	t.Run("warnings", func(t *testing.T) {
		w, _ := harbour(t)
		out := apply(t, w, wish("gen_hydrogen_basic", "missile_launcher_common_n"), nil, false)
		want := []FittingProblem{{Kind: ProblemNoThrust}, {Kind: ProblemNoSensor}, {Kind: ProblemNoAmmo, SlotKind: "external"}}
		if !out.Applied || !reflect.DeepEqual(out.Problems, want) {
			t.Fatalf("got %+v", out)
		}
	})
	t.Run("same module twice in the hold", func(t *testing.T) {
		w, o := harbour(t)
		apply(t, w, wish(plain...), []StoredModule{{"turret_basic", 1}, {"turret_basic", 0}, {"turret_basic", 2}}, false)
		if len(o.cargo) != 2 || o.cargo[1].Quantity != 3 {
			t.Fatalf("got %+v", o.cargo)
		}
	})
	t.Run("switched off instead", func(t *testing.T) {
		w, o := harbour(t)
		m := wish("gen_hydrogen_basic", "sprint_thruster_common_n", "shield_basic")
		m[2].Off = true
		if out := apply(t, w, m, nil, false); !out.Applied || o.attrs.shieldCapacity != 0 || o.modules[2].Off != true {
			t.Fatalf("got %+v", out)
		}
	})
}

// TestOverfullHold: old data can be overfull. A refit may leave it so, but not add to it.
func TestOverfullHold(t *testing.T) {
	w, o := harbour(t)
	o.cargo[0].Quantity = 1000
	if out := apply(t, w, wish("gen_hydrogen_basic"), nil, false); !out.Applied {
		t.Fatalf("refused although nothing was added: %+v", out)
	}
	if out := apply(t, w, wish("gen_hydrogen_basic"), []StoredModule{{"battery_common_n", 1}}, false); out.Applied || out.Problems[0].Kind != ProblemHold {
		t.Fatalf("got %+v", out)
	}
	// A cargo bay makes room, and cannot go while it is needed. The switch does not matter.
	bays := wish("gen_hydrogen_basic", "cargo_bay_common_n", "cargo_bay_common_n", "cargo_bay_common_n")
	bays[1].Off = true
	if out := apply(t, w, bays, nil, false); !out.Applied || out.Info.CargoCapacityVolume != 900 {
		t.Fatalf("got %+v", out)
	}
	if out := apply(t, w, wish("gen_hydrogen_basic"), nil, false); out.Applied || problemKinds(out)[0] != ProblemHold {
		t.Fatalf("removed a full cargo bay: %+v", out)
	}
}

// TestRefitNeedsStationAndPeace: near a station, and ten seconds after a fight.
func TestRefitNeedsStationAndPeace(t *testing.T) {
	w, o := harbour(t)
	tick := func(seconds int) {
		for range seconds * 10 {
			w.Tick(100 * time.Millisecond)
		}
	}
	check := func(when string, access FittingAccess, kinds ...FittingProblemKind) {
		t.Helper()
		if got := w.Observe(1, nil, 0, 0).Access; got != access {
			t.Errorf("%s: access %+v, want %+v", when, got, access)
		}
		out := apply(t, w, wish(plain...), nil, false)
		if !slices.Equal(problemKinds(out), kinds) || out.Applied != (len(kinds) == 0) || out.Info == nil {
			t.Errorf("%s: %+v, want %v", when, out, kinds)
		}
	}
	allowed := FittingAccess{Allowed: true}
	fighting := FittingAccess{Reason: ProblemInCombat}
	away := FittingAccess{Reason: ProblemNoStation}
	check("at the station", allowed)

	target := dummy(2, 0, 100)
	target.health = 1e9
	w.objects[2] = target
	w.SetFire(1, 2)
	tick(1)
	w.CeaseFire(1)
	check("after firing", fighting, ProblemInCombat)
	if p := apply(t, w, nil, nil, true).Problems[0]; p.Amount < 9 || p.Amount > 10 {
		t.Errorf("wait %v s", p.Amount)
	}
	tick(8)
	check("nine seconds later", fighting, ProblemInCombat)
	tick(2)
	check("eleven seconds later", allowed)

	o.x = -501
	check("too far", away, ProblemNoStation)
	w.SetFire(1, 2)
	tick(1)
	w.CeaseFire(1)
	check("too far and in a fight", away, ProblemNoStation, ProblemInCombat)
	if out := apply(t, w, wish(plain...), nil, true); out.Info == nil || len(out.Problems) != 2 {
		t.Errorf("a preview must work anywhere: %+v", out)
	}
	o.x = -499
	tick(11)
	check("just in range", allowed)

	// A station the ship cannot see is none: the answer must not give it away.
	for range 20 {
		w.objects[9].modules = append(w.objects[9].modules, Module{Params: catalog.ModuleParams{Jammer: 1000}})
	}
	w.objects[9].recompute()
	check("jammed station", away, ProblemNoStation)
	delete(w.objects, 9)
	check("destroyed station", away, ProblemNoStation)
}

// TestMissIsNotNoticed: whether somebody unseen shoots and misses must not show in
// anything the target learns, so both worlds have to look the same to it.
func TestMissIsNotNoticed(t *testing.T) {
	type view struct {
		self   ObjectState
		access FittingAccess
		events int
		out    FittingOutcome
	}
	run := func(shooting bool, roll float64) (views []view) {
		w, _ := harbour(t)
		w.SetRNG(func() float64 { return roll })
		ghost := warship("skiff", plain)
		ghost.ID, ghost.y = 5, 2000
		ghost.attrs.jammer = 1e6
		w.objects[5] = ghost
		if shooting {
			w.SetFire(5, 1)
		}
		cursor := uint64(0)
		for range 50 {
			w.Tick(100 * time.Millisecond)
			obs := w.Observe(1, nil, 0, cursor)
			cursor = obs.Cursor
			if len(obs.Contacts) != 1 {
				t.Fatalf("the attacker should be invisible")
			}
			views = append(views, view{obs.Self, obs.Access, len(obs.Events), apply(t, w, wish(plain...), nil, true)})
		}
		if shooting && ghost.cargo[0].Quantity == 180 {
			t.Fatalf("it never fired")
		}
		return views
	}
	peace := run(false, 0.999)
	if missed := run(true, 0.999); !reflect.DeepEqual(peace, missed) {
		t.Errorf("the target can tell that somebody missed it")
	}
	hit := run(true, 0)
	if last := hit[len(hit)-1]; last.access.Reason != ProblemInCombat {
		t.Errorf("a hit is a fight: %+v", last.access)
	}
}

// TestConditionAfterRefit: no refit makes anything better but the plates.
func TestConditionAfterRefit(t *testing.T) {
	w, o := harbour(t)
	o.health, o.shield, o.armour = 100, 250, 10
	step := func(name string, shield, armour float64, keys ...string) {
		t.Helper()
		if out := apply(t, w, wish(keys...), nil, false); !out.Applied {
			t.Fatalf("%s: %+v", name, out)
		}
		if o.health != 100 || o.shield != shield || o.armourNow() != armour {
			t.Errorf("%s: hull %v shield %v armour %v, want 100 %v %v", name, o.health, o.shield, o.armourNow(), shield, armour)
		}
	}
	step("same again", 250, 10, plain...)
	step("larger shield", 250, 10, "gen_hydrogen_basic", "shield_generator_rare_n", "armour_plates_common_n")
	step("smaller shield keeps its share", 250.0/750*320, 10, "gen_hydrogen_basic", "fast_shield_common_n", "armour_plates_common_n")
	step("and back", 250.0/750*320, 10, "gen_hydrogen_basic", "shield_basic", "armour_plates_common_n")
	step("no shield", 0, 10, "gen_hydrogen_basic", "armour_plates_common_n")
	step("a shield again", 0, 10, "gen_hydrogen_basic", "shield_basic", "armour_plates_common_n")
	step("more plates are all new", 0, 1000, "gen_hydrogen_basic", "shield_basic", "armour_plates_common_n", "armour_plates_common_n")
	o.armour = 300
	step("other modules leave the armour alone", 0, 300, "gen_hydrogen_basic", "thruster_ion", "armour_plates_common_n", "armour_plates_common_n")
	step("no plates", 0, 0, "gen_hydrogen_basic", "thruster_ion")

	// Undamaged stays undamaged, whatever a refit does to the mass.
	o.stampFull()
	step2 := func(keys ...string) {
		apply(t, w, wish(keys...), nil, false)
		if o.health != o.maxHealth() {
			t.Errorf("%v: hull %v of %v", keys, o.health, o.maxHealth())
		}
	}
	step2(plain...)
	step2()

	// The energy store does not fill up either.
	apply(t, w, wish("gen_hydrogen_basic", "battery_common_n"), nil, false)
	if o.energy > builtinEnergy {
		t.Errorf("a new battery is full: %v", o.energy)
	}
}

func TestSwitchModule(t *testing.T) {
	w := New()
	o := warship("skiff", plain) // no station anywhere
	o.ID, o.armour = 1, 200
	w.objects[1] = o
	set := func(kind string, index uint32, on bool) FittingOutcome {
		t.Helper()
		out, ok := w.SwitchModule(1, kind, index, on)
		if !ok {
			t.Fatal("gone")
		}
		return out
	}
	mass := o.attrs.totalMass
	if out := set("internal", 1, false); !out.Applied || o.shield != 0 || o.attrs.powerDraw != 65 || out.Info.Modules[1].Running || out.Info.Modules[1].Enabled {
		t.Fatalf("shield off: %+v", out)
	}
	if out := set("internal", 1, true); !out.Applied || o.shield != 0 || o.maxShield() != 500 {
		t.Fatalf("shield on: %+v, shield %v", out, o.shield)
	}
	if set("internal", 3, false); o.armourNow() != 0 || o.combatStats().MaxArmour != 0 {
		t.Errorf("armour off: %v", o.armourNow())
	}
	if set("internal", 3, true); o.armourNow() != 200 {
		t.Errorf("armour on again: want the 200 it had, got %v", o.armourNow())
	}
	if out := set("internal", 2, false); o.attrs.maxSpeed != 0 || !slices.Contains(problemKinds(out), ProblemNoThrust) {
		t.Errorf("engine off: %+v", out)
	}
	if o.attrs.totalMass != mass {
		t.Errorf("mass %d, was %d", o.attrs.totalMass, mass)
	}
	// Without the engine the generator still carries too much to be switched off.
	if out := set("internal", 0, false); out.Applied || out.Problems[0] != (FittingProblem{ProblemPower, true, "", 0, 55}) || out.Info == nil || o.modules[0].Off {
		t.Errorf("generator off: %+v", out)
	}
	for _, slot := range []WantedModule{{SlotKind: "internal", SlotIndex: 9}, {SlotKind: "", SlotIndex: 0}, {SlotKind: "external", SlotIndex: math.MaxUint32}} {
		if out := set(slot.SlotKind, slot.SlotIndex, true); out.Applied || out.Info != nil || out.Problems[0].Kind != ProblemInvalid {
			t.Errorf("slot %+v: %+v", slot, out)
		}
	}
	if _, ok := w.SwitchModule(77, "internal", 0, true); ok {
		t.Errorf("switched a module of nobody")
	}
}

// TestSwitchOnOverdraw: refused, and nothing changes. An old ship without enough power
// can still be put in order step by step.
func TestSwitchOnOverdraw(t *testing.T) {
	w := New()
	o := warship("skiff", []string{"gen_hydrogen_basic", "sprint_thruster_common_n", "shield_basic", "turret_basic", "sensor_basic"})
	o.ID = 1
	w.objects[1] = o // 130 of 100
	if len(o.attrs.weapons) != 0 || o.attrs.scanner != 0 || o.attrs.thrust != 0 || o.attrs.shieldCapacity == 0 {
		t.Fatalf("cutoff: %+v", o.attrs)
	}
	on := func(kind string, index uint32, on bool) bool {
		out, _ := w.SwitchModule(1, kind, index, on)
		return out.Applied
	}
	if !on("external", 0, false) || !on("external", 1, false) || !on("internal", 2, false) {
		t.Fatalf("switching off must always be possible for a consumer")
	}
	if o.attrs.thrust == 0 {
		t.Fatalf("75 of 100 and the engine does not run")
	}
	if on("internal", 2, true) || o.modules[2].Off != true || o.attrs.thrust == 0 {
		t.Fatalf("overdraw was accepted")
	}
	if !on("external", 1, true) || on("external", 0, true) == false {
		t.Fatalf("90 and 100 of 100 are fine")
	}
}

// TestNoFasterFire: neither a refit nor a switch gives a shot earlier than waiting.
func TestNoFasterFire(t *testing.T) {
	w, o := harbour(t)
	w.rng = func() float64 { return 0.999 }
	w.objects[2] = dummy(2, 100, 0)
	apply(t, w, wish("gen_hydrogen_basic", "gen_hydrogen_basic", "thruster_ion", "turret_basic", "missile_launcher_common_n"), nil, false)
	if left := o.cooldowns[slotRef{"external", 0}]; left != 0 {
		t.Errorf("the cannon that stayed waits %v", left)
	}
	if left := o.cooldowns[slotRef{"external", 1}]; left != 3 {
		t.Errorf("a new launcher waits %v, want a full cooldown", left)
	}
	if apply(t, w, wish(plain...), nil, false); len(o.cooldowns) != 0 {
		t.Errorf("cooldowns of removed weapons stayed: %v", o.cooldowns)
	}

	// Two cannons and switching all the time: at most as many shots as without.
	shots := func(switching bool) int64 {
		w := New()
		w.rng = func() float64 { return 0.999 }
		o := warship("skiff", []string{"gen_hydrogen_basic", "turret_basic", "turret_basic"})
		o.ID = 1
		o.modules[2].Off = true
		o.recompute()
		w.objects[1], w.objects[2] = o, dummy(2, 100, 0)
		w.SetFire(1, 2)
		for i := range 200 {
			if switching {
				w.SwitchModule(1, "external", uint32(i%2), false)
				w.SwitchModule(1, "external", uint32((i+1)%2), true)
			}
			w.Tick(100 * time.Millisecond)
		}
		return 180 - o.cargo[0].Quantity
	}
	if still, busy := shots(false), shots(true); busy > still {
		t.Errorf("%d shots by switching, %d without", busy, still)
	}
}

// TestScanReachIsForScansOnly: a long-range scanner scans further, sees no further, and
// its scan is noticed like any other.
func TestScanReachIsForScansOnly(t *testing.T) {
	near := warship("corvette", []string{"gen_hydrogen_basic", "sensor_basic"})
	far := warship("corvette", []string{"gen_hydrogen_basic", "sensor_basic", "long_range_scanner_common_n"})
	target := warship("corvette", []string{"gen_hydrogen_basic", "sensor_basic"})
	for _, tc := range []struct {
		dist      float64
		near, far ScanLevel
	}{{3400, ScanFull, ScanFull}, {5000, ScanBasic, ScanFull}, {6600, ScanSilhouette, ScanBasic}, {9700, ScanSilhouette, ScanBasic}} {
		target.x = tc.dist
		if n, f := near.scans(target), far.scans(target); n != tc.near || f != tc.far {
			t.Errorf("at %v: levels %d and %d, want %d and %d", tc.dist, n, f, tc.near, tc.far)
		}
		if near.sees(target) != far.sees(target) || target.sees(near) != target.sees(far) {
			t.Errorf("at %v: the scanner changes passive sight", tc.dist)
		}
	}
	if near.info().SensorRange != far.info().SensorRange {
		t.Errorf("the scanner changes the sensor range")
	}
}

// TestLoadClampsCondition: numbers saved under an older catalog can be too large.
func TestLoadClampsCondition(t *testing.T) {
	big := int64(99999)
	o := warship("skiff", plain)
	w := New()
	w.Load([]Seed{{ID: 1, TypeKey: "skiff", BaseMass: 1000, Modules: o.modules, Health: &big, Shield: &big, Armour: &big}})
	if got := w.objects[1]; got.health != 850 || got.shield != 500 || got.armour != 500 {
		t.Errorf("hull %v, shield %v, armour %v", got.health, got.shield, got.armour)
	}
}
