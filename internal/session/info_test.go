package session_test

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// dialWorld connects and authenticates against a ticking world with the seeds.
func dialWorld(t *testing.T, seeds ...game.Seed) net.Conn {
	t.Helper()
	w := game.New()
	w.SetSpawnLoadout(0)
	w.Load(seeds)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	t.Cleanup(stop)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	authenticate(t, conn)
	return conn
}

// ownInfoWithin collects the SelfInfo and CargoUpdate messages arriving within d, and
// the numbers of new contacts.
func ownInfoWithin(t *testing.T, conn net.Conn, d time.Duration) (infos []*pb.SelfInfo, cargo []*pb.CargoUpdate, contacts []uint64) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(d))
	for {
		m, err := wire.ReadServerMessage(conn)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return infos, cargo, contacts
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if si := m.GetSelfInfo(); si != nil {
			infos = append(infos, si)
		}
		if cu := m.GetCargoUpdate(); cu != nil {
			cargo = append(cargo, cu)
		}
		if oe := m.GetObjectEnter(); oe != nil {
			contacts = append(contacts, oe.ObjectId)
		}
	}
}

func ammo(cu *pb.CargoUpdate) int64 {
	for _, c := range cu.GetCargo() {
		if c.Item == "ammunition" {
			return c.Quantity
		}
	}
	return 0
}

// TestCargoUpdateOnShots checks the hold is sent at login, once per shot while
// firing, and not at all while idle or merely flying.
func TestCargoUpdateOnShots(t *testing.T) {
	conn := dialWorld(t, game.Seed{ID: 1, X: 100, TypeKey: "asteroid", BaseMass: 1_000_000})

	sendMove(t, conn, 500, 0)
	infos, cargo, contacts := ownInfoWithin(t, conn, 700*time.Millisecond)
	if len(contacts) != 1 {
		t.Fatalf("want one contact, got %v", contacts)
	}
	if len(infos) != 1 || len(cargo) != 1 {
		t.Fatalf("while idle: want one SelfInfo and one CargoUpdate, got %d and %d", len(infos), len(cargo))
	}
	full := ammo(cargo[0])
	others := cargo[0].UsedVolume - full
	if full <= 0 || others < 0 || cargo[0].CapacityVolume != 300 {
		t.Fatalf("initial CargoUpdate: %v", cargo[0])
	}

	sendFire(t, conn, contacts[0])
	infos, cargo, _ = ownInfoWithin(t, conn, 2500*time.Millisecond) // one shot per second
	if len(cargo) < 2 || len(cargo) > 4 {
		t.Fatalf("while firing: want about 3 CargoUpdates, got %d", len(cargo))
	}
	for i, cu := range cargo {
		if want := full - int64(i) - 1; ammo(cu) != want || cu.UsedVolume != want+others {
			t.Fatalf("CargoUpdate %d: want %d left, got %v", i, want, cu)
		}
	}
	if len(infos) != 0 {
		t.Fatalf("firing must not repeat SelfInfo, got %d", len(infos))
	}

	sendFire(t, conn, 0)
	ownInfoWithin(t, conn, 300*time.Millisecond) // whatever was still under way
	if infos, cargo, _ = ownInfoWithin(t, conn, 1300*time.Millisecond); len(infos)+len(cargo) != 0 {
		t.Fatalf("after ceasing fire: got %d SelfInfo and %d CargoUpdate", len(infos), len(cargo))
	}
}

// populated adds the path of every field set in m, including those of nested
// messages, to paths.
func populated(m protoreflect.Message, prefix string, paths map[string]bool) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		path := prefix + string(fd.Name())
		paths[path] = true
		if fd.IsList() && fd.Message() != nil {
			for i := range v.List().Len() {
				populated(v.List().Get(i).Message(), path+".", paths)
			}
		}
		return true
	})
}

// allFields adds the path of every field md declares, including nested ones.
func allFields(md protoreflect.MessageDescriptor, prefix string, paths map[string]bool) {
	for i := range md.Fields().Len() {
		fd := md.Fields().Get(i)
		path := prefix + string(fd.Name())
		paths[path] = true
		if fd.Message() != nil {
			allFields(fd.Message(), path+".", paths)
		}
	}
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestScanWireGating scans the same ship at three distances and compares the fields
// that really cross the wire. FULL must fill everything the message declares, which
// also proves that the lower levels had something to withhold.
func TestScanWireGating(t *testing.T) {
	ship := func(id uint64, x int64) game.Seed {
		return game.Seed{
			ID: id, X: x, Name: "Marauder", TypeKey: "corvette", BaseMass: 4000,
			Slots: []catalog.Slot{{Kind: "internal", Size: "N", Count: 4}}, CargoCapacity: 200,
			Modules: []game.Module{
				{Key: "gen", Name: "Gen", SizeClass: "N", SlotKind: "internal", SlotIndex: 0, Mass: 1,
					Params: catalog.ModuleParams{PowerOutput: 100, EnergyCapacity: 50}, Tier: catalog.TierCommon},
				{Key: "all", Name: "All", SizeClass: "N", SlotKind: "internal", SlotIndex: 1, Mass: 1,
					Params: catalog.ModuleParams{ShieldCapacity: 5, RechargeRate: 1, PowerDraw: 1, Thrust: 9000,
						Scanner: 10, Jammer: 10, Damage: 5, Range: 5, Cooldown: 1, AmmoItem: "ammunition", AmmoPerShot: 1,
						Armour: 9, WeaponClass: catalog.Cannon, EnergyPerShot: 3}},
			},
			Cargo: []game.Cargo{{Item: "ammunition", Name: "Ammunition", Category: "ammunition", UnitMass: 2, UnitVolume: 1, Quantity: 50},
				{Item: "shield_basic", Name: "Shield Generator", Category: "module", Tier: catalog.TierRare, UnitMass: 9, UnitVolume: 4, Quantity: 1}},
		}
	}
	conn := dialWorld(t, ship(1, 100), ship(2, 5000), ship(3, 8000))

	everything := map[string]bool{}
	allFields((&pb.SelfInfo{}).ProtoReflect().Descriptor(), "", everything)
	delete(everything, "modules.enabled") // the owner's switch is never told
	levels := map[int64]struct {          // by position
		level  pb.ScanLevel
		fields []string
	}{
		100: {pb.ScanLevel_SCAN_LEVEL_FULL, sorted(everything)},
		5000: {pb.ScanLevel_SCAN_LEVEL_BASIC, []string{"jammer", "mass", "max_speed", "name", "power_draw",
			"power_production", "scanner", "shield_capacity", "shield_recharge", "type_key"}},
		8000: {pb.ScanLevel_SCAN_LEVEL_SILHOUETTE, []string{"mass", "type_key"}},
	}
	numbers := map[int64]uint64{}
	for range levels {
		oe := readEnter(t, conn)
		for x := range levels {
			if d := oe.Position.X - x; max(d, -d) <= oe.Uncertainty {
				numbers[x] = oe.ObjectId
			}
		}
	}
	for x, want := range levels {
		sendScan(t, conn, numbers[x])
		var sr *pb.ScanResult
		for sr == nil {
			sr = readServer(t, conn).GetScanResult() // beacons interleave with the reply
		}
		got := map[string]bool{}
		populated(sr.Info.ProtoReflect(), "", got)
		if sr.ObjectId != numbers[x] || sr.Level != want.level || !reflect.DeepEqual(sorted(got), want.fields) {
			t.Errorf("ship at %d: want %v with %v\ngot %v with %v", x, want.level, want.fields, sr.Level, sorted(got))
		}
		if exact := sr.Stats != nil; exact != (want.level >= pb.ScanLevel_SCAN_LEVEL_BASIC) {
			t.Errorf("ship at %d: exact condition sent: %v", x, exact)
		}
	}
}
