package session

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// docked starts a session for a skiff next to a station.
func docked(t *testing.T) (*stage, []*pb.ServerMessage) {
	ship := testShip(t, 1, "skiff", 0, 0, "gen_hydrogen_basic", "shield_basic", "thruster_ion", "turret_basic", "sensor_basic")
	ship.Cargo[0].Quantity = 100
	return newStage(t, ship, testShip(t, 2, "station", 2000, 0))
}

func fittingOf(id uint32, preview bool, keys ...string) *pb.ApplyFitting {
	out := &pb.ApplyFitting{RequestId: id, Preview: preview}
	next := map[string]uint32{}
	for _, key := range keys {
		m, _ := catalog.ModuleByKey(key)
		out.Modules = append(out.Modules, &pb.FittedModule{SlotKind: m.SlotKind, SlotIndex: next[m.SlotKind], TypeKey: key, Enabled: true})
		next[m.SlotKind]++
	}
	return out
}

// TestLoginOrder: what a client learns about its own ship, and in which order.
func TestLoginOrder(t *testing.T) {
	_, login := docked(t)
	if got := kinds(login)[:5]; !reflect.DeepEqual(got, []string{"self_assign", "self_update", "self_info", "cargo_update", "fitting_access"}) {
		t.Fatalf("got %v", got)
	}
	if u := login[1].GetSelfUpdate(); u.Energy != 300 || u.MaxEnergy != 300 {
		t.Errorf("energy: %v", u)
	}
	if !login[4].GetFittingAccess().Allowed {
		t.Errorf("no access next to a station: %v", login[4])
	}
	for _, m := range login[2].GetSelfInfo().Modules {
		if !m.Enabled || m.Tier != pb.ModuleTier_MODULE_TIER_COMMON {
			t.Errorf("module %v", m)
		}
	}
}

// TestRefitOverTheWire: the answer comes first, then everything that changed, at once
// although a SelfInfo was sent a moment ago.
func TestRefitOverTheWire(t *testing.T) {
	s, _ := docked(t)
	keys := []string{"gen_hydrogen_basic", "gen_hydrogen_basic", "fast_shield_common_n", "sprint_thruster_common_n", "laser_rare_n", "sensor_basic"}

	s.live.requestPreview(fittingOf(1, true, keys...))
	got := s.step()
	if len(got) != 1 || got[0].GetFittingResult() == nil {
		t.Fatalf("a preview must send its result only, got %v", kinds(got))
	}
	preview := got[0].GetFittingResult()

	order := fittingOf(2, false, keys...)
	order.Stored = []*pb.StoredModule{{TypeKey: "shield_basic", Quantity: 1}}
	s.live.order(order)
	got = s.step()
	if want := []string{"fitting_result", "self_update", "self_info", "cargo_update"}; !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("want %v, got %v", want, kinds(got))
	}
	result, info, hold := got[0].GetFittingResult(), got[2].GetSelfInfo(), got[3].GetCargoUpdate()
	if !result.Applied || result.RequestId != 2 || !proto.Equal(result.Info, info) {
		t.Fatalf("the result is not what the ship became:\n%v\n%v", result, info)
	}
	if preview.RequestId != 1 || !preview.Preview || preview.Applied || preview.Info.PowerDraw != info.PowerDraw || !proto.Equal(preview.Info.Modules[4], info.Modules[4]) {
		t.Errorf("the preview was different: %v", preview)
	}
	if c := hold.Cargo[len(hold.Cargo)-1]; c.Category != "module" || c.Item != "shield_basic" || c.Tier != pb.ModuleTier_MODULE_TIER_COMMON {
		t.Errorf("spare module: %v", c)
	}
	if u := info.Weapons[0]; u.WeaponClass != "laser" || u.EnergyPerShot != 75 || info.Modules[4].Tier != pb.ModuleTier_MODULE_TIER_RARE {
		t.Errorf("weapon: %v", u)
	}

	s.live.order(&pb.SwitchModule{RequestId: 3, SlotKind: "internal", SlotIndex: 2})
	got = s.step()
	if r := got[0].GetFittingResult(); !r.GetApplied() || r.RequestId != 3 || got[2].GetSelfInfo().Modules[2].Enabled {
		t.Fatalf("switch: %v", got)
	}
}

// TestAccessFollowsCombat: firing ends the access and ten seconds later it is back.
func TestAccessFollowsCombat(t *testing.T) {
	s, _ := docked(t)
	s.world.SetFire(1, 2)
	fired := s.step()
	s.world.CeaseFire(1)
	var access *pb.FittingAccess
	for _, m := range fired {
		if a := m.GetFittingAccess(); a != nil {
			access = a
		}
	}
	if access == nil || access.Allowed || access.Reason != pb.FittingProblemKind_FITTING_PROBLEM_KIND_IN_COMBAT {
		t.Fatalf("after a shot: %v", fired)
	}
	for i := 1; i <= 101; i++ {
		for _, m := range s.step() {
			if a := m.GetFittingAccess(); a != nil {
				if !a.Allowed || i != 100 {
					t.Fatalf("step %d: %v", i, a)
				}
				return
			}
		}
	}
	t.Fatalf("access never came back")
}

// TestFittingFlood: of many previews only the newest is answered, no order is lost, and
// the catalogue is sent at a limited rate.
func TestFittingFlood(t *testing.T) {
	s, _ := docked(t)
	for i := range uint32(10_000) {
		s.live.requestPreview(fittingOf(i, true, "gen_hydrogen_basic"))
		s.live.requestCatalog()
	}
	if got := s.step(); !reflect.DeepEqual(kinds(got), []string{"fitting_result", "module_catalog"}) || got[0].GetFittingResult().RequestId != 9999 {
		t.Fatalf("got %v", kinds(got))
	} else if n := len(got[1].GetModuleCatalog().Modules); n != len(catalog.Modules) {
		t.Fatalf("%d modules", n)
	}
	s.live.requestCatalog()
	for i := 1; ; i++ {
		if got := s.step(); len(got) > 0 {
			if got[0].GetModuleCatalog() == nil || i != 20 {
				t.Fatalf("step %d: %v", i, kinds(got))
			}
			break
		}
	}

	const orders = 500
	go func() {
		for i := range uint32(orders) {
			s.live.order(fittingOf(i, false, "gen_hydrogen_basic"))
		}
	}()
	next := uint32(0)
	for deadline := time.Now().Add(10 * time.Second); next < orders; {
		if time.Now().After(deadline) {
			t.Fatalf("only %d answers", next)
		}
		results := 0
		for _, m := range s.step() {
			if r := m.GetFittingResult(); r != nil {
				if r.RequestId != next {
					t.Fatalf("answer %d after %d", r.RequestId, next)
				}
				next++
				results++
			}
		}
		if results > ordersPerStep {
			t.Fatalf("%d orders in one step", results)
		}
	}

	// A reader that waits with a full queue must not outlive the session.
	done := make(chan struct{})
	go func() {
		for range orderQueue + 1 {
			s.live.order(fittingOf(1, false))
		}
		close(done)
	}()
	close(s.live.quit)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the reader hangs")
	}
}

// TestHostileFittingMessages: nothing a client can send does more than fail.
func TestHostileFittingMessages(t *testing.T) {
	s, _ := docked(t)
	before, _, _ := s.world.InfoSince(1, 0)
	for i, order := range []any{
		&pb.ApplyFitting{Modules: []*pb.FittedModule{nil}},
		&pb.ApplyFitting{Stored: []*pb.StoredModule{nil}},
		&pb.ApplyFitting{Modules: []*pb.FittedModule{{SlotKind: "SECRET", SlotIndex: 1 << 31, TypeKey: "shield_basic"}}},
		&pb.ApplyFitting{Stored: []*pb.StoredModule{{TypeKey: "shield_basic", Quantity: -1 << 63}}},
		&pb.ApplyFitting{Modules: make([]*pb.FittedModule, 200_000)},
		&pb.SwitchModule{SlotKind: "SECRET", SlotIndex: 1<<32 - 1},
	} {
		s.live.order(order)
		got := s.step()
		r := got[0].GetFittingResult()
		if len(got) != 1 || r.Applied || r.Info != nil || len(r.Problems) == 0 || r.Problems[0].SlotKind != "" {
			t.Errorf("message %d: %v", i, got)
		}
	}
	if after, _, _ := s.world.InfoSince(1, 0); !reflect.DeepEqual(before, after) {
		t.Errorf("the ship changed")
	}
}

// TestCatalogMessage: complete, with keys that fit the rest of the protocol.
func TestCatalogMessage(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range moduleCatalog().Modules {
		if seen[m.TypeKey] || m.Name == "" || m.Group == "" || m.Family == "" || m.Description == "" || m.Tier == 0 ||
			m.SlotKind != "internal" && m.SlotKind != "external" || m.SizeClass == "" || m.Mass <= 0 || m.Volume <= 0 || len(m.Effects) == 0 {
			t.Errorf("incomplete: %v", m)
		}
		seen[m.TypeKey] = true
	}
	t.Logf("%d modules, %d bytes", len(seen), proto.Size(moduleCatalog()))
	if p := pb.FittingProblemKind(game.ProblemNoSensor); fmt.Sprint(p) != "FITTING_PROBLEM_KIND_NO_SENSOR" {
		t.Errorf("the problem kinds differ from the wire: %v", p)
	}
}
