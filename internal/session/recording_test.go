package session

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// recorder is a connection that keeps what is written to it.
type recorder struct {
	net.Conn
	buf bytes.Buffer
}

func (r *recorder) Write(b []byte) (int, error) { return r.buf.Write(b) }

// take returns the messages written since the last call.
func (r *recorder) take(t *testing.T) (out []*pb.ServerMessage) {
	t.Helper()
	for r.buf.Len() > 0 {
		m, err := wire.ReadServerMessage(&r.buf)
		if err != nil {
			t.Fatalf("recorded message: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// testShip builds a seed from the catalog. Its name is unique and must never show up
// outside a scan.
func testShip(t *testing.T, id uint64, class string, x, y int64, modules ...string) game.Seed {
	t.Helper()
	c, ok := catalog.ClassByKey(class)
	if !ok {
		t.Fatalf("no class %q", class)
	}
	s := game.Seed{ID: id, X: x, Y: y, Name: fmt.Sprintf("SECRET-%d", id), TypeKey: class,
		BaseMass: c.BaseMass, Slots: c.Slots, CargoCapacity: c.BaseCargoVolume,
		Cargo: []game.Cargo{{Item: "ammunition", Name: "Ammunition", UnitMass: 2, UnitVolume: 1, Quantity: 500}}}
	next := map[string]int{}
	for _, key := range modules {
		m, ok := catalog.ModuleByKey(key)
		if !ok {
			t.Fatalf("no module %q", key)
		}
		s.Modules = append(s.Modules, game.Module{Key: m.Key, Name: m.Name, SizeClass: m.SizeClass,
			SlotKind: m.SlotKind, SlotIndex: next[m.SlotKind], Mass: m.Mass, Params: m.Params, Tier: m.Tier})
		next[m.SlotKind]++
	}
	return s
}

// oracle works out what the client may know, from the rules in docs/sensors.md and the
// true state of the world. It shares no code with the sensor model on purpose.
type oracle struct {
	world  *game.World
	own    uint64
	jammer map[uint64]float64
	level  map[uint64]pb.SensorLevel // by object, as last expected
	locked uint64                    // object of the last successful scan
	fought time.Time                 // last shot or hit the client was told of
}

// access is what the client may be told about refitting. It is worked out from messages
// the client gets anyway: a missed shot from out of the dark must not show here.
func (o *oracle) access(now time.Time, stations ...uint64) (want *pb.FittingAccess, unsure bool) {
	near := false
	for _, id := range stations {
		dist, _, _, _ := o.distanceAndRange(id)
		near = near || dist <= 2500
		unsure = unsure || math.Abs(dist-2500) < 2
	}
	switch {
	case !near:
		return &pb.FittingAccess{Reason: pb.FittingProblemKind_FITTING_PROBLEM_KIND_NO_STATION}, unsure
	case now.Sub(o.fought) < 10*time.Second:
		return &pb.FittingAccess{Reason: pb.FittingProblemKind_FITTING_PROBLEM_KIND_IN_COMBAT}, unsure
	}
	return &pb.FittingAccess{Allowed: true}, unsure
}

const oracleScanner = 100 // the recorded ship has one basic sensor

func (o *oracle) distanceAndRange(id uint64) (dist, reach float64, st game.ObjectState, ok bool) {
	self, _ := o.world.Get(o.own)
	st, ok = o.world.Get(id)
	size := map[string]float64{"skiff": 0.8, "corvette": 1, "hauler": 1.2, "asteroid": 1.2, "cruiser": 1.4, "station": 2}[st.TypeKey]
	reach = 10000 * size / (1 + o.jammer[id]/(oracleScanner+50))
	return math.Hypot(float64(st.X-self.X), float64(st.Y-self.Y)), reach, st, ok
}

// expect returns the message content for an object, or nil if it must not be known.
// The position of a mere contact is left empty. unsure means the object is so close to
// a limit that rounding decides.
func (o *oracle) expect(id uint64) (want *pb.ObjectUpdate, unsure bool) {
	dist, reach, st, ok := o.distanceAndRange(id)
	if !ok {
		return nil, false
	}
	held := o.level[id]
	level := pb.SensorLevel_SENSOR_LEVEL_NONE
	for _, step := range []struct {
		level pb.SensorLevel
		share float64
	}{
		{pb.SensorLevel_SENSOR_LEVEL_CONTACT, 1},
		{pb.SensorLevel_SENSOR_LEVEL_SILHOUETTE, 0.7},
		{pb.SensorLevel_SENSOR_LEVEL_IDENTIFIED, 0.4},
	} {
		limit := reach * step.share
		if held >= step.level {
			limit *= 1.05
		}
		unsure = unsure || math.Abs(dist-limit) < 2
		if dist <= limit {
			level = step.level
		}
	}
	if level > pb.SensorLevel_SENSOR_LEVEL_NONE && st.TypeKey == "station" {
		level = pb.SensorLevel_SENSOR_LEVEL_IDENTIFIED
	}
	o.level[id] = level
	want = &pb.ObjectUpdate{Level: level}
	switch level {
	case pb.SensorLevel_SENSOR_LEVEL_NONE:
		return nil, unsure
	case pb.SensorLevel_SENSOR_LEVEL_CONTACT:
		want.Uncertainty = 1309 // half the diagonal of a 1000 cell + 600 + rounding
	default:
		want.Position = &pb.Vec2{X: st.X, Y: st.Y}
		want.SizeClass = map[string]string{"skiff": "S", "corvette": "N", "hauler": "B", "asteroid": "B", "cruiser": "H", "station": "M"}[st.TypeKey]
	}
	if level == pb.SensorLevel_SENSOR_LEVEL_IDENTIFIED {
		want.TypeKey = st.TypeKey
		want.Hull = oracleBand(st.Stats.Health, st.Stats.MaxHealth)
		want.Shield = oracleBand(st.Stats.Shield, st.Stats.MaxShield)
	}
	unsure = unsure || o.locked == id && math.Abs(dist-reach*0.65) < 2
	if o.locked == id && dist <= reach*0.65 {
		s := st.Stats
		want.Stats = &pb.CombatStats{Health: s.Health, MaxHealth: s.MaxHealth, Shield: s.Shield, MaxShield: s.MaxShield,
			Power: s.Power, MaxPower: s.MaxPower, Armour: s.Armour, MaxArmour: s.MaxArmour}
	}
	return want, unsure
}

func ammunitionIn(hold *pb.CargoUpdate) int64 {
	for _, c := range hold.Cargo {
		if c.Item == "ammunition" {
			return c.Quantity
		}
	}
	return 0
}

func oracleBand(v, m float64) pb.ConditionBand {
	switch {
	case m == 0 || v <= 0:
		return pb.ConditionBand_CONDITION_BAND_NONE
	case v < m/4:
		return pb.ConditionBand_CONDITION_BAND_CRITICAL
	case v < m*0.6:
		return pb.ConditionBand_CONDITION_BAND_DAMAGED
	case v < m*0.95:
		return pb.ConditionBand_CONDITION_BAND_GOOD
	}
	return pb.ConditionBand_CONDITION_BAND_FULL
}

// asUpdate brings an ObjectEnter into the shape of an ObjectUpdate; both carry the
// same.
func asUpdate(e *pb.ObjectEnter) *pb.ObjectUpdate {
	return &pb.ObjectUpdate{ObjectId: e.ObjectId, Position: e.Position, Stats: e.Stats, Level: e.Level,
		Uncertainty: e.Uncertainty, TypeKey: e.TypeKey, SizeClass: e.SizeClass, Hull: e.Hull, Shield: e.Shield}
}

// matches compares a message with what the oracle allows, field by field.
func matches(got, want *pb.ObjectUpdate, truth game.ObjectState) error {
	got = proto.Clone(got).(*pb.ObjectUpdate)
	got.ObjectId = 0
	if want.Position == nil { // a rough one: on the grid and within the uncertainty
		p := got.Position
		off := math.Hypot(float64(p.GetX()-truth.X), float64(p.GetY()-truth.Y))
		if off > float64(want.Uncertainty) || mod(p.GetX(), 1000) != 500 || mod(p.GetY(), 1000) != 500 {
			return fmt.Errorf("rough position %v for (%d,%d)", p, truth.X, truth.Y)
		}
		got.Position = nil
	}
	if !proto.Equal(got, want) {
		return fmt.Errorf("sent %v, allowed %v", got, want)
	}
	return nil
}

func mod(a, b int64) int64 { return ((a % b) + b) % b }

// numbersIn calls f for every number anywhere in a message.
func numbersIn(m protoreflect.Message, f func(path string, v uint64)) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		one := func(v protoreflect.Value) {
			switch x := v.Interface().(type) {
			case protoreflect.Message:
				numbersIn(x, func(path string, n uint64) { f(string(fd.Name())+"."+path, n) })
			case uint64:
				f(string(fd.Name()), x)
			case uint32:
				f(string(fd.Name()), uint64(x))
			case int64:
				f(string(fd.Name()), uint64(x))
			case float64:
				f(string(fd.Name()), uint64(x))
			}
		}
		if fd.IsList() {
			for i := range v.List().Len() {
				one(v.List().Get(i))
			}
		} else {
			one(v)
		}
		return true
	})
}

// TestRecordedSessionTellsOnlyWhatSensorsShow plays ten minutes with ships that
// approach, pass, fight, jam and scan, and checks every message to one client against
// the oracle.
func TestRecordedSessionTellsOnlyWhatSensorsShow(t *testing.T) {
	const sessions = 16
	recorded := make([]map[string]int, sessions)
	t.Run("sessions", func(t *testing.T) {
		for seed := range sessions {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				recorded[seed] = recordSession(t, rand.New(rand.NewPCG(uint64(seed), 1)))
			})
		}
	})
	total := map[string]int{}
	for _, coverage := range recorded {
		for kind, n := range coverage {
			total[kind] += n
		}
	}
	t.Log(total)
	for _, kind := range []string{
		"enter SENSOR_LEVEL_CONTACT", "update SENSOR_LEVEL_CONTACT", "update SENSOR_LEVEL_SILHOUETTE", "update SENSOR_LEVEL_IDENTIFIED",
		"exact", "leave", "own hit", "hit by unseen", "destroyed", "warning, seen", "warning, unseen", "scan refused",
		"scan SCAN_LEVEL_FAILED", "scan SCAN_LEVEL_SILHOUETTE", "scan SCAN_LEVEL_BASIC", "scan SCAN_LEVEL_FULL", "decoy scanned",
		"access allowed", "access FITTING_PROBLEM_KIND_NO_STATION", "access FITTING_PROBLEM_KIND_IN_COMBAT",
		"refit", "refit refused", "preview", "switched", "catalogue", "missed by unseen",
	} {
		if total[kind] == 0 {
			t.Errorf("never happened: %s", kind)
		}
	}
}

// recordSession plays one session and returns how often each kind of thing happened.
func recordSession(t *testing.T, rng *rand.Rand) map[string]int {
	const base = 7_000_000_000 // ids that cannot be confused with other numbers
	const (
		own = base + iota
		visitor
		jammed
		decoy
		station
		asteroid
		ghost // so well jammed that it is never seen, and shooting at us
		farA  // two that fight far away
		farB
		escort
		harbour // a station the recorded ship comes and goes at
	)
	engine := []string{"gen_hydrogen_basic", "gen_hydrogen_basic", "shield_basic", "thruster_ion"}
	fitted := func(more ...string) []string { return append(append([]string{}, engine...), more...) }
	w := game.New()
	missing := rng.IntN(2) == 0 // whether shots hit, for a while at a time
	w.SetRNG(func() float64 {
		if missing {
			return 0.999
		}
		return 0
	})
	// The recorded ship has to survive everything, and always has the one sensor the
	// oracle knows.
	ownFitting := []string{"hydrogen_generator_common_h", "shield_generator_rare_h", "ion_thruster_common_b", "turret_basic", "sensor_basic"}
	seeds := []game.Seed{
		testShip(t, own, "cruiser", 0, 0, ownFitting...),
		testShip(t, visitor, "corvette", 12000, 500, fitted("turret_basic", "sensor_basic")...),
		testShip(t, jammed, "skiff", -9000, 3000, fitted("turret_basic", "jammer_basic")...),
		testShip(t, decoy, "skiff", 2500, -2500, fitted("jammer_decoy", "turret_basic")...),
		testShip(t, station, "station", 15000, 9000, "gen_hydrogen_basic", "shield_basic"),
		testShip(t, asteroid, "asteroid", -3000, -6000),
		testShip(t, ghost, "cruiser", 1500, 1500, fitted("turret_basic")...),
		testShip(t, farA, "corvette", 90000, 0, fitted("turret_basic", "sensor_basic")...),
		testShip(t, farB, "corvette", 91000, 0, fitted("turret_basic", "sensor_basic")...),
		testShip(t, harbour, "station", 2550, 0, "gen_hydrogen_basic"),
		testShip(t, escort, "corvette", 5000, 5000, fitted("turret_basic", "sensor_basic")...),
	}
	weak := int64(120)
	for i := range seeds {
		if id := seeds[i].ID; id == jammed || id == escort || id == visitor {
			seeds[i].Health = &weak // so that some do not live to see the end
		}
		if seeds[i].ID == ghost {
			seeds[i].Cargo[0].Quantity = 100_000 // it never stops
			seeds[i].Modules = append(seeds[i].Modules, game.Module{Key: "x", SlotKind: "external", Params: catalog.ModuleParams{Jammer: 1e6}})
		}
	}
	w.Load(seeds)
	bot := w.SpawnFor().ID
	w.SetTarget(bot, 7000, -7000)

	real := map[uint64]bool{bot: true}
	for _, s := range seeds {
		real[s.ID] = true
	}
	o := &oracle{world: w, own: own, level: map[uint64]pb.SensorLevel{}, jammer: map[uint64]float64{jammed: 100, ghost: 1e6}}

	conn := &recorder{}
	st, _ := w.Get(own)
	l := newLive(conn, w, st)
	now := time.Now()
	if err := l.begin(now); err != nil {
		t.Fatal(err)
	}

	known := map[uint64]uint64{}            // contact number → object
	sent := map[uint64]*pb.ObjectUpdate{}   // contact number → last message
	usedNumbers := map[uint64]bool{0: true} // a number must never come back
	lastName := ""                          // the name the decoy showed last
	var ownNumber, scanning uint64          // as told by the server
	var scanDue time.Time
	coverage := map[string]int{}
	var access *pb.FittingAccess // as last told
	ammunition := int64(-1)      // of the own ship, as last told
	requests := uint32(0)        // number of the last fitting request
	answered := map[uint32]bool{}

	check := func(messages []*pb.ServerMessage) {
		t.Helper()
		expected := map[uint64]*pb.ObjectUpdate{}
		unsure := map[uint64]bool{}
		lockBefore := o.locked
		for id := range real {
			if id != own {
				expected[id], unsure[id] = o.expect(id)
			}
		}
		destroyed := map[uint64]bool{}
		for _, m := range messages {
			payload := m.ProtoReflect().Get(m.ProtoReflect().WhichOneof(m.ProtoReflect().Descriptor().Oneofs().Get(0))).Message()
			numbersIn(payload, func(path string, n uint64) {
				if n == decoy && path == "object_id" && m.GetScanResult() != nil && m.GetScanResult().Level == 0 {
					return // echo of the guess below
				}
				if real[n] {
					t.Fatalf("real object id in %s: %v", path, m)
				}
			})
			raw, _ := proto.Marshal(m)
			if strings.Contains(string(raw), "SECRET") && m.GetSelfInfo() == nil && m.GetScanResult() == nil && m.GetFittingResult().GetInfo().GetName() != fmt.Sprintf("SECRET-%d", own) {
				t.Fatalf("a name outside a scan: %v", m)
			}

			switch m := m.Msg.(type) {
			case *pb.ServerMessage_SelfAssign:
				ownNumber = m.SelfAssign.ObjectId
				usedNumbers[ownNumber] = true
			case *pb.ServerMessage_SelfUpdate:
				if m.SelfUpdate.ObjectId != ownNumber {
					t.Fatalf("SelfUpdate for %d", m.SelfUpdate.ObjectId)
				}
			case *pb.ServerMessage_SelfInfo:
				if m.SelfInfo.Name != fmt.Sprintf("SECRET-%d", own) {
					t.Fatalf("SelfInfo of another ship: %v", m.SelfInfo)
				}
			case *pb.ServerMessage_CargoUpdate:
				if n := ammunitionIn(m.CargoUpdate); n != ammunition {
					if ammunition >= 0 {
						o.fought = now // the own ship fired
					}
					ammunition = n
				}
			case *pb.ServerMessage_FittingAccess:
				if access != nil && proto.Equal(access, m.FittingAccess) {
					t.Fatalf("access repeated: %v", access)
				}
				access = m.FittingAccess
				coverage[map[bool]string{true: "access allowed", false: "access " + access.Reason.String()}[access.Allowed]]++
			case *pb.ServerMessage_FittingResult:
				r := m.FittingResult
				if r.RequestId == 0 || r.RequestId > requests || answered[r.RequestId] {
					t.Fatalf("answer to no request: %v", r)
				}
				answered[r.RequestId] = true
				if r.Info != nil && r.Info.Name != fmt.Sprintf("SECRET-%d", own) {
					t.Fatalf("a result about another ship: %v", r)
				}
				for _, p := range r.Problems {
					// It is answered before the events of the same step are reported.
					if p.Kind == pb.FittingProblemKind_FITTING_PROBLEM_KIND_IN_COMBAT && (p.Amount <= 0 || p.Amount > 10) {
						t.Fatalf("in combat for %v s", p.Amount)
					}
				}
				switch {
				case r.Preview && r.Applied:
					t.Fatalf("a preview was applied")
				case r.Preview:
					coverage["preview"]++
				case r.Applied:
					coverage[map[bool]string{true: "refit", false: "switched"}[r.RequestId%2 == 0]]++
				default:
					coverage["refit refused"]++
				}
			case *pb.ServerMessage_ModuleCatalog:
				if len(m.ModuleCatalog.Modules) != len(catalog.Modules) {
					t.Fatalf("a catalogue with %d modules", len(m.ModuleCatalog.Modules))
				}
				coverage["catalogue"]++
			case *pb.ServerMessage_ObjectEnter:
				got := asUpdate(m.ObjectEnter)
				if usedNumbers[got.ObjectId] {
					t.Fatalf("number %d was used before", got.ObjectId)
				}
				usedNumbers[got.ObjectId] = true
				id, _ := l.contacts.object(got.ObjectId)
				known[got.ObjectId], sent[got.ObjectId] = id, got
				coverage["enter "+got.Level.String()]++
			case *pb.ServerMessage_ObjectUpdate:
				got := m.ObjectUpdate
				if known[got.ObjectId] == 0 {
					t.Fatalf("update for an unknown contact: %v", got)
				}
				if proto.Equal(got, sent[got.ObjectId]) {
					t.Fatalf("update without any visible change: %v", got)
				}
				sent[got.ObjectId] = got
				coverage["update "+got.Level.String()]++
				if got.Stats != nil {
					coverage["exact"]++
				}
			case *pb.ServerMessage_ObjectLeave:
				n := m.ObjectLeave.ObjectId
				if known[n] == 0 {
					t.Fatalf("leave for an unknown contact %d", n)
				}
				if _, alive := w.Get(known[n]); !alive && !destroyed[n] {
					t.Fatalf("contact %d was destroyed but simply left", n)
				}
				if o.locked == known[n] {
					o.locked = 0
				}
				delete(o.level, known[n])
				delete(known, n)
				delete(sent, n)
				coverage["leave"]++
			case *pb.ServerMessage_ObjectDamaged:
				d := m.ObjectDamaged
				if known[d.ObjectId] == 0 && d.ObjectId != ownNumber || d.SourceId != 0 && d.SourceId != ownNumber && known[d.SourceId] == 0 {
					t.Fatalf("a hit nobody here could see: %v", d)
				}
				if d.ObjectId == ownNumber && d.SourceId == 0 {
					coverage["hit by unseen"]++
				}
				if d.SourceId == ownNumber || d.ObjectId == ownNumber {
					o.fought = now
				}
				if d.SourceId == ownNumber {
					coverage["own hit"]++
					if sent[d.ObjectId].Level < pb.SensorLevel_SENSOR_LEVEL_SILHOUETTE {
						t.Fatalf("hit a mere contact: %v", sent[d.ObjectId])
					}
				}
			case *pb.ServerMessage_ObjectDestroyed:
				n := m.ObjectDestroyed.ObjectId
				if known[n] == 0 {
					t.Fatalf("destruction of an unknown contact %d", n)
				}
				destroyed[n] = true
				coverage["destroyed"]++
			case *pb.ServerMessage_ScanWarning:
				if n := m.ScanWarning.ObjectId; n == 0 {
					coverage["warning, unseen"]++
				} else if known[n] == 0 {
					t.Fatalf("warning about an unknown contact %d", n)
				} else {
					coverage["warning, seen"]++
				}
			case *pb.ServerMessage_ScanStarted:
				scanning, scanDue = m.ScanStarted.ObjectId, now.Add(time.Duration(m.ScanStarted.DurationMs)*time.Millisecond)
				if m.ScanStarted.DurationMs != 1500 || known[scanning] == 0 {
					t.Fatalf("started: %v", m.ScanStarted)
				}
			case *pb.ServerMessage_ScanResult:
				r := m.ScanResult
				if r.ObjectId != scanning {
					// Only a request that cannot start is answered without a start.
					if r.Level != pb.ScanLevel_SCAN_LEVEL_FAILED || known[r.ObjectId] != 0 || !proto.Equal(r.Info, &pb.SelfInfo{}) || r.Stats != nil {
						t.Fatalf("result without a scan: %v", r)
					}
					coverage["scan refused"]++
					break
				}
				id := known[scanning]
				dist, reach, truth, _ := o.distanceAndRange(id)
				want := pb.ScanLevel_SCAN_LEVEL_FAILED
				limits := []float64{reach, reach * 0.65, reach * 0.35}
				for i, limit := range limits {
					if dist <= limit && expected[id] != nil {
						want = pb.ScanLevel(i + 1)
					}
					if math.Abs(dist-limit) < 2 {
						want = r.Level
					}
				}
				if r.Level != want {
					t.Fatalf("scan level %v, want %v at %.0f of %.0f", r.Level, want, dist, reach)
				}
				if want != pb.ScanLevel_SCAN_LEVEL_FAILED && now.Before(scanDue) {
					t.Fatalf("scan finished early")
				}
				i := r.Info
				if hidden := i.Name + i.TypeKey; want == pb.ScanLevel_SCAN_LEVEL_FAILED && (hidden != "" || i.Mass != 0) ||
					want < pb.ScanLevel_SCAN_LEVEL_BASIC && (i.Name != "" || i.MaxSpeed != 0 || i.Scanner != 0 || r.Stats != nil) ||
					want < pb.ScanLevel_SCAN_LEVEL_FULL && (i.Modules != nil || i.Weapons != nil || i.Cargo != nil || i.Slots != nil || i.SensorRange != 0 || i.CargoUsedVolume != 0 || i.Armour != 0 || i.EnergyCapacity != 0) {
					t.Fatalf("scan at %v shows too much: %v", want, r)
				}
				for _, m := range i.Modules {
					if m.Enabled {
						t.Fatalf("a scan tells what the owner switched on: %v", m)
					}
				}
				if want >= pb.ScanLevel_SCAN_LEVEL_BASIC {
					if r.Stats.GetHealth() != truth.Stats.Health || r.Stats.GetShield() != truth.Stats.Shield || r.Stats.GetArmour() != truth.Stats.Armour {
						t.Fatalf("scan condition %v, want %+v", r.Stats, truth.Stats)
					}
					if id == decoy {
						coverage["decoy scanned"]++
						if i.Name == lastName {
							t.Fatalf("the decoy used %q twice in a row", i.Name)
						}
						lastName = i.Name
						if strings.Contains(i.Name, "SECRET") || strings.Contains(m.ScanResult.String(), "jammer_decoy") {
							t.Fatalf("the decoy gave itself away: %v", r)
						}
					} else if id != bot && i.Name != fmt.Sprintf("SECRET-%d", id) {
						t.Fatalf("scan of %d shows name %q", id, i.Name)
					}
				}
				if want > pb.ScanLevel_SCAN_LEVEL_FAILED {
					o.locked = id
				} else if o.locked == id {
					o.locked = 0
				}
				scanning = 0
				coverage["scan "+want.String()]++
			}
		}

		if want, unsure := o.access(now, station, harbour); !unsure && !proto.Equal(access, want) {
			t.Fatalf("access %v, but from what the client knows it is %v (last fight %v ago)", access, want, now.Sub(o.fought))
		}

		// What the client knows now is exactly what it may know: nothing more, and
		// nothing out of date.
		present := map[uint64]bool{}
		for n, id := range known {
			present[id] = true
			truth, _ := w.Get(id)
			if unsure[id] {
				o.level[id] = sent[n].Level
				continue
			}
			if expected[id] == nil {
				t.Fatalf("contact %d (%s) should be lost", n, truth.TypeKey)
			}
			if o.locked != lockBefore {
				expected[id].Stats = sent[n].Stats // the lock takes effect with the next step
			}
			if err := matches(sent[n], expected[id], truth); err != nil {
				t.Fatalf("contact %d (%s): %v", n, truth.TypeKey, err)
			}
		}
		for id, want := range expected {
			if want != nil && !present[id] && !unsure[id] {
				t.Fatalf("object %d should be a contact: %v", id, want)
			}
			if !present[id] {
				delete(o.level, id)
			}
		}
	}
	check(conn.take(t))
	ghostShots := int64(math.MaxInt64) // what the ghost has left

	anyContact := func() uint64 {
		for n := range known { // random order
			return n
		}
		return 0
	}
	// refit asks for a new fitting: the old one, or one with other weapons and plates. No
	// laser, since the check above learns of the own shots from the ammunition.
	refit := func(preview bool) *pb.ApplyFitting {
		requests += 2 - requests%2 // even: fittings, odd: switches
		out := &pb.ApplyFitting{RequestId: requests, Preview: preview}
		keys := ownFitting
		if rng.IntN(2) == 0 {
			keys = append(append([]string{}, ownFitting...), "armour_plates_rare_b", "battery_common_n", "cannon_advanced_n")
			out.Stored = []*pb.StoredModule{{TypeKey: "missile_launcher_common_n", Quantity: 1}}
		}
		next := map[string]uint32{}
		for _, key := range keys {
			m, _ := catalog.ModuleByKey(key)
			out.Modules = append(out.Modules, &pb.FittedModule{SlotKind: m.SlotKind, SlotIndex: next[m.SlotKind], TypeKey: key, Enabled: true})
			next[m.SlotKind]++
		}
		return out
	}
	for i := range 6000 {
		if i%400 == 0 {
			missing = !missing
		}
		if i%150 == 0 {
			for _, id := range []uint64{visitor, jammed, decoy, escort, bot} {
				if rng.IntN(2) == 0 {
					w.SetTarget(id, rng.Int64N(34000)-17000, rng.Int64N(14000)-7000)
				}
			}
			w.SetTarget(own, rng.Int64N(4000)-2000, rng.Int64N(4000)-2000)
			w.SetFire(ghost, own)
			w.SetFire(farA, farB)
			w.SetFire(visitor, jammed)
			w.SetFire(jammed, visitor)
			w.BeginScan(ghost, own, now)
			w.BeginScan(visitor, own, now)
			w.BeginScan(farB, farA, now)
		}
		switch rng.IntN(60) {
		case 0:
			l.requestScan(anyContact())
		case 1:
			l.requestScan(rng.Uint64()) // made up
		case 2:
			l.requestScan(decoy) // a guessed object id is as unknown as any other number
		case 3:
			l.fire(anyContact())
		case 4:
			l.fire(visitor)
		case 5:
			l.fire(0)
		case 6:
			l.order(refit(false))
		case 7:
			l.requestPreview(refit(true))
		case 8:
			requests += 1 + requests%2
			l.order(&pb.SwitchModule{RequestId: requests, SlotKind: "external", SlotIndex: 0, Enabled: rng.IntN(3) > 0})
		case 9:
			l.requestCatalog()
		}
		w.Tick(100 * time.Millisecond)
		now = now.Add(100 * time.Millisecond)
		alive, err := l.step(now)
		if err != nil || !alive {
			t.Fatalf("step %d: alive=%v err=%v", i, alive, err)
		}
		check(conn.take(t))
		hold, _, _ := w.CargoSince(ghost, 0)
		if left := hold.Cargo[0].Quantity; left < ghostShots {
			if missing {
				coverage["missed by unseen"]++
			}
			ghostShots = left
		}
	}
	return coverage
}
