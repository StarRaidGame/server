package game

import (
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestDetectionRange(t *testing.T) {
	for _, tc := range []struct {
		scanner, jammer float64
		size            string
		want            float64
	}{
		{100, 0, "N", 10000},
		{0, 0, "N", 4000}, // blind, but not entirely
		{100, 0, "S", 8000},
		{100, 0, "B", 12000},
		{100, 0, "H", 14000},
		{100, 0, "M", 20000},
		{100, 0, "", 10000}, // unknown size counts as normal
		{200, 0, "N", 16000},
		{10000, 0, "N", 20000}, // capped
		{100, 100, "N", 6000},
		{0, 100, "N", 4000.0 / 3},
	} {
		if got := detectionRange(tc.scanner, tc.jammer, tc.size); !near(got, tc.want) {
			t.Errorf("scanner %v jammer %v size %q: want %v, got %v", tc.scanner, tc.jammer, tc.size, tc.want, got)
		}
	}
}

func TestPassiveAndScanLevels(t *testing.T) {
	for _, tc := range []struct {
		dist    float64
		passive SensorLevel
		scan    ScanLevel
	}{
		{0, SensorIdentified, ScanFull},
		{3500, SensorIdentified, ScanFull},
		{3501, SensorIdentified, ScanBasic},
		{4000, SensorIdentified, ScanBasic},
		{4001, SensorSilhouette, ScanBasic},
		{6500, SensorSilhouette, ScanBasic},
		{6501, SensorSilhouette, ScanSilhouette},
		{7000, SensorSilhouette, ScanSilhouette},
		{7001, SensorContact, ScanSilhouette},
		{10000, SensorContact, ScanSilhouette},
		{10001, SensorNone, ScanFailed},
	} {
		if got := passiveLevel(tc.dist, 10000, false); got != tc.passive {
			t.Errorf("%v: want passive level %d, got %d", tc.dist, tc.passive, got)
		}
		if got := scanLevel(tc.dist, 10000); got != tc.scan {
			t.Errorf("%v: want scan level %d, got %d", tc.dist, tc.scan, got)
		}
		structure := SensorIdentified
		if tc.passive == SensorNone {
			structure = SensorNone
		}
		if got := passiveLevel(tc.dist, 10000, true); got != structure {
			t.Errorf("structure at %v: want level %d, got %d", tc.dist, structure, got)
		}
	}
}

// TestKeptLevel: a level is gained at its limit and lost 5 % further out.
func TestKeptLevel(t *testing.T) {
	for _, tc := range []struct {
		held SensorLevel
		dist float64
		want SensorLevel
	}{
		{SensorNone, 10200, SensorNone},
		{SensorContact, 10200, SensorContact},
		{SensorContact, 10501, SensorNone},
		{SensorContact, 7100, SensorContact}, // the margin never raises a level
		{SensorSilhouette, 7100, SensorSilhouette},
		{SensorSilhouette, 7351, SensorContact},
		{SensorIdentified, 4100, SensorIdentified},
		{SensorIdentified, 4201, SensorSilhouette},
		{SensorIdentified, 7200, SensorSilhouette}, // falls through two levels, one with margin
		{SensorIdentified, 20000, SensorNone},
		{SensorContact, 3000, SensorIdentified},
	} {
		if got := keptLevel(tc.held, tc.dist, 10000, false); got != tc.want {
			t.Errorf("held %d at %v: want %d, got %d", tc.held, tc.dist, tc.want, got)
		}
	}
}

func TestConditionBand(t *testing.T) {
	for _, tc := range []struct {
		value, maximum float64
		want           ConditionBand
	}{
		{0, 0, BandNone}, {0, 100, BandNone}, {-5, 100, BandNone},
		{1, 100, BandCritical}, {24.9, 100, BandCritical}, {25, 100, BandDamaged}, {59.9, 100, BandDamaged},
		{60, 100, BandGood}, {94.9, 100, BandGood}, {95, 100, BandFull}, {100, 100, BandFull}, {101, 100, BandFull},
	} {
		if got := conditionBand(tc.value, tc.maximum); got != tc.want {
			t.Errorf("%v of %v: want band %d, got %d", tc.value, tc.maximum, tc.want, got)
		}
	}
}

func TestScanNoticed(t *testing.T) {
	for _, tc := range []struct {
		dist float64
		view SensorLevel
		want bool
	}{
		{2000, SensorNone, true}, {2001, SensorNone, false}, {2001, SensorContact, false},
		{5000, SensorSilhouette, true}, {5000, SensorIdentified, true},
	} {
		if got := scanNoticed(tc.dist, tc.view); got != tc.want {
			t.Errorf("at %v with level %d: want %v", tc.dist, tc.view, tc.want)
		}
	}
}

// contactRevealLevel is the lowest passive level that fills each Contact field.
var contactRevealLevel = map[string]SensorLevel{
	"Level": SensorContact, "X": SensorContact, "Y": SensorContact,
	"SizeClass": SensorSilhouette,
	"TypeKey":   SensorIdentified, "Hull": SensorIdentified, "Shield": SensorIdentified,
}

// TestContactRevealsByLevel checks every field of a contact at every level, so a new
// one cannot be added without deciding who may see it.
func TestContactRevealsByLevel(t *testing.T) {
	o := fit(1000, shieldFitting(), nil)
	o.ID, o.name, o.typeKey, o.x, o.y = 7, "Secret", "corvette", 12345, 6789
	o.stampFull()
	for level := SensorContact; level <= SensorIdentified; level++ {
		c := o.contact(level, false)
		v := reflect.ValueOf(c)
		for i := range v.NumField() {
			name := v.Type().Field(i).Name
			from, listed := contactRevealLevel[name]
			switch name {
			case "ID":
				continue // replaced before sending
			case "Uncertainty":
				if (c.Uncertainty > 0) != (level == SensorContact) {
					t.Errorf("level %d: uncertainty %d", level, c.Uncertainty)
				}
				continue
			case "Stats", "HasStats":
				if !v.Field(i).IsZero() {
					t.Errorf("level %d: exact condition without a scan", level)
				}
				continue
			}
			if !listed {
				t.Errorf("Contact.%s: decide its level in contact() and contactRevealLevel", name)
			}
			if got := !v.Field(i).IsZero(); got != (level >= from) {
				t.Errorf("level %d: %s filled = %v", level, name, got)
			}
		}
		if exact := c.X == 12345 && c.Y == 6789; exact != (level > SensorContact) {
			t.Errorf("level %d: position (%d,%d)", level, c.X, c.Y)
		}
	}
	if c := o.contact(SensorSilhouette, true); !c.HasStats || c.Stats != o.combatStats() || c.TypeKey != "" {
		t.Errorf("a locked contact should carry the exact condition and nothing else more, got %+v", c)
	}
}

// TestRoughPosition: the true position is always within the uncertainty that is
// reported, the value changes rarely, and it is the same for every observer, however
// often the contact is lost and found.
func TestRoughPosition(t *testing.T) {
	w := New()
	const cx, cy = -4_109_000_000, -1_086_000_000 // the real scale
	w.Load([]Seed{
		{ID: 1, X: cx, Y: cy, Modules: []Module{sensorModule(t)}},
		{ID: 2, X: cx + 100, Y: cy, Modules: []Module{sensorModule(t)}},
		{ID: 3, X: cx + 8500, Y: cy, BaseMass: 1000, Modules: skiffModules()},
	})
	rng := rand.New(rand.NewPCG(1, 2))
	seen := func(observer uint64) (Contact, bool) {
		for _, c := range w.Observe(observer, nil, 0, 0).Contacts {
			if c.ID == 3 {
				return c, c.Level == SensorContact
			}
		}
		return Contact{}, false
	}
	ship := w.objects[3]
	changes, samples := 0, 0
	var last Contact
	for i := range 20000 {
		if i%100 == 0 {
			w.SetTarget(3, cx+8500+rng.Int64N(2000)-1000, cy+rng.Int64N(2000)-1000)
		}
		w.Tick(100 * time.Millisecond)
		a, okA := seen(1)
		b, okB := seen(2)
		if !okA || !okB {
			continue
		}
		samples++
		if a != b {
			t.Fatalf("two observers get different rough positions: %+v and %+v", a, b)
		}
		if off := math.Hypot(float64(a.X)-ship.x, float64(a.Y)-ship.y); off > float64(a.Uncertainty) {
			t.Fatalf("position is off by %v, more than the reported %d", off, a.Uncertainty)
		}
		if a != last {
			changes++
			last = a
		}
	}
	if samples < 10000 || changes < 5 || changes > samples/20 {
		t.Errorf("%d changes in %d samples", changes, samples)
	}
}

// TestObserveLevels checks that size, jammer and structure enter through the world,
// and that detection reaches beyond 10,000 units.
func TestObserveLevels(t *testing.T) {
	w := New()
	jammer := Module{Params: catalog.ModuleParams{Jammer: 100}}
	w.Load([]Seed{
		{ID: 1, Modules: []Module{sensorModule(t)}, TypeKey: "skiff"},
		{ID: 2, X: 19000, TypeKey: "station"},
		{ID: 3, X: 11000, TypeKey: "asteroid"},
		{ID: 4, X: 10500, TypeKey: "corvette"},
		{ID: 5, X: 3000, TypeKey: "corvette", Modules: []Module{jammer}},
		{ID: 6, X: 3000, TypeKey: "corvette"},
	})
	got := map[uint64]SensorLevel{}
	for _, c := range w.Observe(1, nil, 0, 0).Contacts {
		got[c.ID] = c.Level
	}
	want := map[uint64]SensorLevel{2: SensorIdentified, 3: SensorContact, 5: SensorSilhouette, 6: SensorIdentified}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("levels: want %v, got %v", want, got)
	}
	// The ship just out of range is kept if it was a contact before.
	kept := w.Observe(1, map[uint64]SensorLevel{4: SensorContact}, 0, 0).Contacts
	if len(kept) != len(want)+1 {
		t.Errorf("a held contact in the margin should stay, got %+v", kept)
	}
}

// TestExactStatsFollowScanLevel: the condition of the tracked contact is exact only
// while a scan from there would be BASIC or better, and only for that contact.
func TestExactStatsFollowScanLevel(t *testing.T) {
	w := New()
	w.Load([]Seed{
		{ID: 1, Modules: []Module{sensorModule(t)}},
		{ID: 2, X: 6400, TypeKey: "corvette"},
		{ID: 3, X: 100, TypeKey: "corvette"},
	})
	exact := func(id uint64) bool {
		for _, c := range w.Observe(1, nil, 2, 0).Contacts {
			if c.ID == id {
				return c.HasStats
			}
		}
		t.Fatalf("object %d not seen", id)
		return false
	}
	if !exact(2) || exact(3) {
		t.Errorf("want exact condition for the tracked contact only")
	}
	w.objects[2].x = 6600
	if exact(2) {
		t.Errorf("exact condition beyond the BASIC scan range")
	}
}

// TestEventWitnesses: a fight is reported to those who can see it, without naming an
// attacker they cannot see, and the victim always learns it was hit.
func TestEventWitnesses(t *testing.T) {
	w := New()
	w.SetRNG(func() float64 { return 0 })
	jam := Module{Params: catalog.ModuleParams{Jammer: 5000}}
	shooter := armed(1, 0, 0, 100, turretModule(t))
	shooter.modules = append(shooter.modules, sensorModule(t), jam)
	shooter.recompute()
	w.objects[1] = shooter
	w.objects[2] = dummy(2, 2000, 0) // the victim does not see the jammed shooter
	w.objects[3] = dummy(3, 5000, 0) // sees the victim, not the shooter
	w.objects[4] = dummy(4, 9000, 0) // sees neither
	w.SetFire(1, 2)
	w.Tick(100 * time.Millisecond)

	for id, want := range map[uint64][]Event{
		1: {{EventDamaged, 2, 1}},
		2: {{EventDamaged, 2, 0}},
		3: {{EventDamaged, 2, 0}},
		4: nil,
	} {
		if got := w.Observe(id, nil, 0, 0).Events; !reflect.DeepEqual(got, want) {
			t.Errorf("observer %d: want %v, got %v", id, want, got)
		}
	}
	// What counts is who saw it when it happened, not who is near when reading.
	w.objects[4].x = 2100
	if got := w.Observe(4, nil, 0, 0).Events; got != nil {
		t.Errorf("observer 4 learned about an earlier fight: %v", got)
	}
}

// TestScanWarnings: noticed scans warn the target only, and not again within the
// interval.
func TestScanWarnings(t *testing.T) {
	w := New()
	for id, x := range map[uint64]float64{1: 0, 2: 1900, 3: 3900, 4: 100} {
		w.objects[id] = dummy(id, x, 0) // range 4000, silhouette to 2800
	}
	now := time.Now()
	warnings := func(id, cursor uint64) []Event { return w.Observe(id, nil, 0, cursor).Events }

	w.BeginScan(1, 2, now)
	w.BeginScan(1, 2, now.Add(4*time.Second))
	if got := warnings(2, 0); !reflect.DeepEqual(got, []Event{{EventScanned, 2, 1}}) {
		t.Fatalf("want one warning, got %v", got)
	}
	if got := append(warnings(1, 0), warnings(4, 0)...); got != nil {
		t.Fatalf("others were told about the scan: %v", got)
	}
	w.BeginScan(4, 2, now)
	w.BeginScan(1, 2, now.Add(5*time.Second))
	if got := warnings(2, 0); len(got) != 3 {
		t.Fatalf("want a warning for the other ship and one after the interval, got %v", got)
	}
	w.BeginScan(1, 3, now) // detected at 3900, but only as a contact
	w.BeginScan(1, 1, now)
	w.BeginScan(1, 77, now)
	if got := append(warnings(3, 0), warnings(1, 0)...); got != nil {
		t.Fatalf("unexpected warnings: %v", got)
	}
}

// TestShotsLightenTheShip: mass, speed and hold agree at any time, but firing does not
// cost hull strength.
func TestShotsLightenTheShip(t *testing.T) {
	w := New()
	w.SetSpawnLoadout(0)
	st := w.SpawnFor()
	w.objects[2] = dummy(2, 100, 0)
	o := w.objects[st.ID]
	hull, mass := o.maxHealth(), o.attrs.totalMass
	w.SetFire(st.ID, 2)
	for range 30 {
		w.Tick(100 * time.Millisecond)
	}
	if got := mass - o.attrs.totalMass; got != 6 {
		t.Fatalf("want 3 shots of mass 2, got %d", got)
	}
	info := o.info()
	if sum := massOf(o.baseMass, info); float64(sum) != info.Mass {
		t.Fatalf("mass %v, but the parts add up to %d", info.Mass, sum)
	}
	if o.maxHealth() != hull {
		t.Fatalf("firing changed the hull strength from %v to %v", hull, o.maxHealth())
	}
	speed := o.attrs.maxSpeed
	o.recompute()
	if o.attrs.maxSpeed != speed {
		t.Fatalf("speed %v, derived afresh %v", speed, o.attrs.maxSpeed)
	}
}
