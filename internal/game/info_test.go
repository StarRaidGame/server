package game

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// sensorModule returns a game Module for the catalog sensor.
func sensorModule(t *testing.T) Module {
	t.Helper()
	m, ok := catalog.ModuleByKey("sensor_basic")
	if !ok {
		t.Fatalf("catalog missing sensor_basic")
	}
	return Module{Mass: m.Mass, Params: m.Params}
}

// TestInfoReflectsAttrsAndFitting checks Info(id) surfaces the derived attributes,
// the installed weapons/cargo, and the object's name.
func TestInfoReflectsAttrsAndFitting(t *testing.T) {
	w := New()
	obj := armed(1, 10, 20, 200, turretModule(t))
	obj.name = "Test Pilot's Ship"
	obj.typeKey = "skiff"
	w.objects[1] = obj

	info, _, ok := w.InfoSince(1, 0)
	if !ok {
		t.Fatalf("InfoSince(1, 0): want ok")
	}
	if info.Name != "Test Pilot's Ship" || info.TypeKey != "skiff" {
		t.Fatalf("identity: got name=%q type=%q", info.Name, info.TypeKey)
	}
	if info.Mass != float64(obj.attrs.totalMass) {
		t.Fatalf("mass: want %d, got %v", obj.attrs.totalMass, info.Mass)
	}
	if len(info.Weapons) != 1 {
		t.Fatalf("weapons: want 1, got %d", len(info.Weapons))
	}
	if info.Weapons[0].Damage != 50 || info.Weapons[0].AmmoItem != "ammunition" {
		t.Fatalf("weapon spec: got %+v", info.Weapons[0])
	}
	if len(info.Cargo) != 1 || info.Cargo[0].Item != "ammunition" || info.Cargo[0].Quantity != 200 {
		t.Fatalf("cargo: got %+v", info.Cargo)
	}
	if _, _, ok := w.InfoSince(999, 0); ok {
		t.Fatalf("InfoSince of a missing object should be !ok")
	}
}

// TestGateInfoTiers pins the cumulative reveal masking, independent of distance.
func TestGateInfoTiers(t *testing.T) {
	full := ObjectInfo{
		Name: "Marauder", TypeKey: "corvette", Mass: 4000, MaxSpeed: 50,
		ShieldCapacity: 500, Scanner: 100,
		Weapons: []WeaponInfo{{Damage: 50}}, Cargo: []CargoInfo{{Item: "ammunition", Quantity: 10}},
	}

	if got := gateInfo(full, ScanFull); len(got.Weapons) != 1 || len(got.Cargo) != 1 || got.Name != "Marauder" {
		t.Fatalf("FULL should reveal everything, got %+v", got)
	}

	basic := gateInfo(full, ScanBasic)
	if basic.Name != "Marauder" || basic.ShieldCapacity != 500 || basic.MaxSpeed != 50 {
		t.Fatalf("BASIC should keep name + condition caps, got %+v", basic)
	}
	if len(basic.Weapons) != 0 || len(basic.Cargo) != 0 {
		t.Fatalf("BASIC should withhold the fitting, got weapons=%d cargo=%d", len(basic.Weapons), len(basic.Cargo))
	}

	sil := gateInfo(full, ScanSilhouette)
	if sil.TypeKey != "corvette" || sil.Mass != 4000 {
		t.Fatalf("SILHOUETTE should keep size/class, got %+v", sil)
	}
	if sil.Name != "" || sil.ShieldCapacity != 0 {
		t.Fatalf("SILHOUETTE should withhold name/condition, got %+v", sil)
	}

	if got := gateInfo(full, ScanFailed); got.TypeKey != "" || got.Mass != 0 || got.Name != "" ||
		len(got.Weapons) != 0 || len(got.Cargo) != 0 {
		t.Fatalf("FAILED should reveal nothing, got %+v", got)
	}
}

// TestWorldScanBuildsGatedReport exercises the full Scan path: a self scan is
// complete; a missing target is FAILED; a near contact yields a populated report.
func TestWorldScanBuildsGatedReport(t *testing.T) {
	w := New()
	observer := fit(1000, []Module{sensorModule(t)}, nil)
	observer.ID = 1
	observer.name, observer.typeKey = "Me", "skiff"
	w.objects[1] = observer

	target := armed(2, 2000, 0, 50, turretModule(t)) // near → FULL
	target.name, target.typeKey = "Marauder", "corvette"
	w.objects[2] = target

	// Self scan → complete readout.
	if r := w.Scan(1, 1); r.Level != ScanFull || r.Info.Name != "Me" {
		t.Fatalf("self scan should be full, got level=%d name=%q", r.Level, r.Info.Name)
	}

	// Missing target → FAILED, no panic.
	if r := w.Scan(1, 999); r.Level != ScanFailed {
		t.Fatalf("scan of missing target should FAIL, got %d", r.Level)
	}

	r := w.Scan(1, 2)
	if r.Level != ScanFull || r.Stats != target.combatStats() {
		t.Fatalf("near contact: want FULL with exact stats, got %+v", r)
	}
	if r.Info.Name != "Marauder" || len(r.Info.Weapons) != 1 {
		t.Fatalf("full report should carry name + weapons, got %+v", r.Info)
	}
}

// moduleKeys lists the readout's modules as "kind index key" in order.
func moduleKeys(info ObjectInfo) []string {
	var out []string
	for _, m := range info.Modules {
		out = append(out, fmt.Sprintf("%s %d %s", m.SlotKind, m.SlotIndex, m.Key))
	}
	return out
}

// TestDevSpawnInfo checks that a dev spawn knows its modules, slots and hold from
// the catalog, with the slots numbered per kind.
func TestDevSpawnInfo(t *testing.T) {
	w := New()
	info, _, ok := w.InfoSince(w.SpawnFor().ID, 0)
	if !ok {
		t.Fatalf("no info for a dev spawn")
	}
	want := []string{
		"internal 0 gen_hydrogen_basic", "internal 1 shield_basic", "internal 2 thruster_ion",
		"external 0 turret_basic", "external 1 sensor_basic",
	}
	if got := moduleKeys(info); !reflect.DeepEqual(got, want) {
		t.Fatalf("modules:\nwant %v\ngot  %v", want, got)
	}
	for _, m := range info.Modules {
		if !m.Running || m.Name == "" || m.SizeClass != "N" || m.Mass <= 0 || len(m.Effects) == 0 {
			t.Fatalf("incomplete module: %+v", m)
		}
	}
	wantShield := []ModuleEffect{{"power_draw", 30}, {"shield_capacity", 500}, {"shield_recharge", 20}}
	if got := info.Modules[1].Effects; !reflect.DeepEqual(got, wantShield) {
		t.Fatalf("shield effects: want %v, got %v", wantShield, got)
	}
	if want := []SlotInfo{{"internal", "N", 3}, {"external", "N", 2}}; !reflect.DeepEqual(info.Slots, want) {
		t.Fatalf("slots: want %v, got %v", want, info.Slots)
	}
	if info.CargoUsedVolume != devSpawnAmmoQty || info.CargoCapacityVolume != 50 {
		t.Fatalf("hold: want %d of 50, got %d of %d", devSpawnAmmoQty, info.CargoUsedVolume, info.CargoCapacityVolume)
	}
	if info.Weapons[0].Name != "Basic Turret" || info.Cargo[0].Name != "Ammunition" {
		t.Fatalf("names: got weapon %q cargo %q", info.Weapons[0].Name, info.Cargo[0].Name)
	}
}

// TestModulesSortedBySlot checks the order does not depend on the order of fitting.
func TestModulesSortedBySlot(t *testing.T) {
	o := fit(1000, []Module{
		{Key: "d", SlotKind: "external", SlotIndex: 1},
		{Key: "b", SlotKind: "internal", SlotIndex: 1},
		{Key: "c", SlotKind: "external", SlotIndex: 0},
		{Key: "a", SlotKind: "internal", SlotIndex: 0},
	}, nil)
	want := []string{"internal 0 a", "internal 1 b", "external 0 c", "external 1 d"}
	if got := moduleKeys(o.info()); !reflect.DeepEqual(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}

// TestStarvedModulesNotRunning checks the readout repeats the overdraw cutoff: the
// thruster goes first, then the shield, and nothing else is ever cut.
func TestStarvedModulesNotRunning(t *testing.T) {
	for _, tc := range []struct {
		output           float64
		thruster, shield bool
	}{{100, true, true}, {50, false, true}, {10, false, false}} {
		o := fit(1000, []Module{
			{Key: "generator", Params: catalog.ModuleParams{PowerOutput: tc.output}},
			{Key: "shield", Params: catalog.ModuleParams{ShieldCapacity: 500, PowerDraw: 30}},
			{Key: "thruster", Params: catalog.ModuleParams{Thrust: 250000, PowerDraw: 40}},
			{Key: "sensor", Params: catalog.ModuleParams{Scanner: 100, PowerDraw: 15}},
			{Key: "mount"},
		}, nil)
		want := map[string]bool{
			"generator": true, "shield": tc.shield, "thruster": tc.thruster, "sensor": true, "mount": true,
		}
		for _, m := range o.info().Modules {
			if m.Running != want[m.Key] {
				t.Errorf("output %v, %s: want running=%v, got %v", tc.output, m.Key, want[m.Key], m.Running)
			}
		}
		if o.attrs.thrusterActive != tc.thruster || o.attrs.shieldActive != tc.shield {
			t.Errorf("output %v: readout disagrees with the derived attributes", tc.output)
		}
	}
}

// infoRevealLevel is the lowest scan level that reveals each ObjectInfo field.
var infoRevealLevel = map[string]ScanLevel{
	"TypeKey":             ScanSilhouette,
	"Mass":                ScanSilhouette,
	"Name":                ScanBasic,
	"MaxSpeed":            ScanBasic,
	"PowerProduction":     ScanBasic,
	"PowerDraw":           ScanBasic,
	"ShieldCapacity":      ScanBasic,
	"ShieldRecharge":      ScanBasic,
	"Scanner":             ScanBasic,
	"Jammer":              ScanBasic,
	"Weapons":             ScanFull,
	"Cargo":               ScanFull,
	"Modules":             ScanFull,
	"Slots":               ScanFull,
	"CargoUsedVolume":     ScanFull,
	"CargoCapacityVolume": ScanFull,
	"SensorRange":         ScanFull,
}

// TestGateInfoDecidesEveryField fills every field of ObjectInfo and checks each
// level reveals exactly the ones it should. A field missing from infoRevealLevel
// fails, so nobody can add one without deciding who may see it.
func TestGateInfoDecidesEveryField(t *testing.T) {
	var full ObjectInfo
	v := reflect.ValueOf(&full).Elem()
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if _, ok := infoRevealLevel[name]; !ok {
			t.Errorf("ObjectInfo.%s: decide its reveal level in gateInfo and infoRevealLevel", name)
		}
		switch f := v.Field(i); f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Float64:
			f.SetFloat(1)
		case reflect.Int64:
			f.SetInt(1)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		default:
			t.Fatalf("ObjectInfo.%s: teach this test to fill a %s", name, f.Kind())
		}
	}
	if len(infoRevealLevel) != v.NumField() {
		t.Errorf("infoRevealLevel has %d entries for %d fields", len(infoRevealLevel), v.NumField())
	}
	for _, level := range []ScanLevel{ScanFailed, ScanSilhouette, ScanBasic, ScanFull} {
		got := reflect.ValueOf(gateInfo(full, level))
		for i := range got.NumField() {
			name := got.Type().Field(i).Name
			if want, revealed := level >= infoRevealLevel[name], !got.Field(i).IsZero(); revealed != want {
				t.Errorf("level %d, field %s: want revealed=%v, got %v", level, name, want, revealed)
			}
		}
	}
}

// TestCargoSinceReportsShots checks a shot is reported once, as cargo and not as a
// change of the attributes, and that a used-up stack leaves the hold.
func TestCargoSinceReportsShots(t *testing.T) {
	w := New()
	w.SetRNG(func() float64 { return 0.999 }) // miss: the shot still costs ammunition
	shooter := armed(1, 0, 0, 2, turretModule(t))
	shooter.cargo[0].UnitVolume = 3
	w.objects[1] = shooter
	w.objects[2] = dummy(2, 100, 0)

	_, infoRev, _ := w.InfoSince(1, 0)
	hold, rev, ok := w.CargoSince(1, 0)
	if !ok || hold.UsedVolume != 6 {
		t.Fatalf("first read: want volume 6, got %+v ok=%v", hold, ok)
	}
	w.Tick(100 * time.Millisecond)
	if _, _, ok := w.CargoSince(1, rev); ok {
		t.Fatalf("idle tick reported a cargo change")
	}

	w.SetFire(1, 2)
	w.Tick(100 * time.Millisecond)
	hold, rev, ok = w.CargoSince(1, rev)
	if !ok || len(hold.Cargo) != 1 || hold.Cargo[0].Quantity != 1 || hold.UsedVolume != 3 {
		t.Fatalf("after a shot: want 1 left, got %+v ok=%v", hold, ok)
	}
	if _, _, ok := w.CargoSince(1, rev); ok {
		t.Fatalf("the same shot was reported twice")
	}

	w.Tick(2 * time.Second)
	if hold, rev, ok = w.CargoSince(1, rev); !ok || len(hold.Cargo) != 0 || hold.UsedVolume != 0 {
		t.Fatalf("after the last shot: want an empty hold, got %+v ok=%v", hold, ok)
	}
	w.Tick(2 * time.Second) // still firing, but there is nothing left to use up
	if _, _, ok := w.CargoSince(1, rev); ok {
		t.Fatalf("firing without ammunition reported a cargo change")
	}
	if _, _, ok := w.InfoSince(1, infoRev); ok {
		t.Fatalf("used ammunition must not count as an attribute change")
	}
}
