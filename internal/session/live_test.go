package session

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xuedi/starraid-server/internal/game"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// stage is a session against a world that only moves when the test says so.
type stage struct {
	t     *testing.T
	world *game.World
	conn  *recorder
	live  *live
	now   time.Time
}

// newStage starts a session for the first seed and returns the messages of the login.
func newStage(t *testing.T, seeds ...game.Seed) (*stage, []*pb.ServerMessage) {
	t.Helper()
	s := &stage{t: t, world: game.New(), conn: &recorder{}, now: time.Now()}
	s.world.SetRNG(func() float64 { return 0 }) // every shot hits
	s.world.Load(seeds)
	st, _ := s.world.Get(seeds[0].ID)
	s.live = newLive(s.conn, s.world, st)
	if err := s.live.begin(s.now); err != nil {
		t.Fatal(err)
	}
	return s, s.conn.take(t)
}

// step lets one tick pass and returns what was sent.
func (s *stage) step() []*pb.ServerMessage {
	s.t.Helper()
	s.world.Tick(100 * time.Millisecond)
	s.now = s.now.Add(100 * time.Millisecond)
	if _, err := s.live.step(s.now); err != nil {
		s.t.Fatal(err)
	}
	return s.conn.take(s.t)
}

// scan runs a scan to its end and returns the result.
func (s *stage) scan(number uint64) *pb.ScanResult {
	s.t.Helper()
	s.live.requestScan(number)
	for range 20 {
		for _, m := range s.step() {
			if r := m.GetScanResult(); r != nil {
				return r
			}
		}
	}
	s.t.Fatalf("no scan result")
	return nil
}

func kinds(messages []*pb.ServerMessage) (out []string) {
	for _, m := range messages {
		r := m.ProtoReflect()
		out = append(out, string(r.WhichOneof(r.Descriptor().Oneofs().Get(0)).Name()))
	}
	return out
}

func observer(t *testing.T) game.Seed {
	return testShip(t, 1, "corvette", 0, 0, "gen_hydrogen_basic", "thruster_ion", "sensor_basic", "turret_basic")
}

func TestScanTiming(t *testing.T) {
	s, _ := newStage(t, observer(t), testShip(t, 2, "corvette", 1000, 0), testShip(t, 3, "corvette", 0, 1000))
	a, b := s.live.contacts.number(2), s.live.contacts.number(3)

	// A flood starts one scan, for the last request.
	for range 10000 {
		s.live.requestScan(b)
	}
	s.live.requestScan(a)
	if got := s.step(); len(got) != 1 || got[0].GetScanStarted().GetObjectId() != a || got[0].GetScanStarted().DurationMs != 1500 {
		t.Fatalf("want one ScanStarted, got %v", got)
	}
	for range 10 {
		if got := s.step(); len(got) != 0 {
			t.Fatalf("early: %v", got)
		}
	}
	// A new scan replaces it and takes the full time. A made-up number does not.
	s.live.requestScan(b)
	s.step()
	s.live.requestScan(12345)
	if got := s.step(); len(got) != 1 || !proto.Equal(got[0].GetScanResult(), &pb.ScanResult{ObjectId: 12345, Info: &pb.SelfInfo{}}) {
		t.Fatalf("unknown number: want FAILED at once, got %v", got)
	}
	steps := 1
	for {
		steps++
		if got := s.step(); len(got) > 0 {
			if r := got[0].GetScanResult(); r.GetObjectId() != b || r.Level != pb.ScanLevel_SCAN_LEVEL_FULL || r.Info.Name != "SECRET-3" {
				t.Fatalf("got %v", got)
			}
			break
		}
	}
	if steps != 15 {
		t.Fatalf("result after %d steps, want 15", steps)
	}
	// Scanning oneself shows everything and locks on nothing.
	if r := s.scan(s.live.contacts.ownNumber); r.Info.GetName() != "SECRET-1" || s.live.tracked != 3 {
		t.Fatalf("self scan: %v, tracked %d", r, s.live.tracked)
	}
}

// TestScanOfLostContact: the scan fails at once, before the contact leaves, and the
// number is then as unknown as a made-up one.
func TestScanOfLostContact(t *testing.T) {
	s, _ := newStage(t, observer(t), testShip(t, 2, "skiff", 1000, 0))
	n := s.live.contacts.number(2)
	s.live.requestScan(n)
	s.step()
	s.world.Despawn(2)
	got := s.step()
	if k := kinds(got); len(k) != 2 || k[0] != "scan_result" || k[1] != "object_leave" || got[0].GetScanResult().Level != 0 {
		t.Fatalf("want FAILED and then the leave, got %v", got)
	}
	s.live.requestScan(n)
	lost := s.step()
	s.live.requestScan(n + 1)
	madeUp := s.step()
	lost[0].GetScanResult().ObjectId++
	if len(lost) != 1 || len(madeUp) != 1 || !proto.Equal(lost[0], madeUp[0]) {
		t.Fatalf("a lost number is answered differently: %v and %v", lost, madeUp)
	}
}

// TestScanLock: exact condition follows the last successful scan.
func TestScanLock(t *testing.T) {
	s, _ := newStage(t, observer(t),
		testShip(t, 2, "corvette", 1000, 0, "gen_hydrogen_basic", "shield_basic"),
		testShip(t, 3, "corvette", 9000, 0),
		testShip(t, 4, "corvette", 0, 1000))
	exact := func() (ids []uint64) {
		for _, k := range s.live.contacts.byID {
			if k.sent.HasStats {
				ids = append(ids, k.sent.ID)
			}
		}
		return ids
	}
	want := func(when string, ids ...uint64) {
		t.Helper()
		s.step()
		if got := exact(); len(got) != len(ids) || len(ids) > 0 && got[0] != ids[0] {
			t.Fatalf("%s: exact condition of %v, want %v", when, got, ids)
		}
	}
	number := s.live.contacts.number
	if r := s.scan(number(2)); r.Stats.GetMaxHealth() <= 0 {
		t.Fatalf("no condition in %v", r)
	}
	want("after a scan", 2)
	s.scan(999)
	want("after a failed scan of another", 2)
	s.scan(number(4))
	want("after a scan of another", 4)
	if r := s.scan(number(3)); r.Level != pb.ScanLevel_SCAN_LEVEL_SILHOUETTE || r.Stats != nil {
		t.Fatalf("far scan: %v", r)
	}
	want("after a silhouette scan of another")

	s.scan(number(2))
	want("locked again", 2)
	s.world.SetFire(1, 2) // now exact values change with every hit
	s.step()
	if u := s.live.contacts.byID[2].sent; u.Stats.Shield >= u.Stats.MaxShield {
		t.Fatalf("the hit does not show: %+v", u)
	}
}

// TestRechargeWithinBandIsSilent: a shield that recharges is no visible change until
// it reaches the next band.
func TestRechargeWithinBandIsSilent(t *testing.T) {
	shield := int64(435) // of 500: GOOD from 300, FULL from 475, which takes 10 s
	target := testShip(t, 2, "corvette", 1000, 0, "gen_hydrogen_basic", "shield_basic")
	target.Shield = &shield
	s, _ := newStage(t, observer(t), target)
	updates := 0
	for range 120 {
		for _, m := range s.step() {
			updates++
			if u := m.GetObjectUpdate(); u.GetShield() != pb.ConditionBand_CONDITION_BAND_FULL {
				t.Fatalf("unexpected %v", m)
			}
		}
	}
	if updates != 1 {
		t.Fatalf("want one update in 12 s, got %d", updates)
	}
}

// TestOwnDestructionIsReported: the last message tells the player, then the session
// ends.
func TestOwnDestructionIsReported(t *testing.T) {
	health := int64(10)
	own := observer(t)
	own.Health = &health
	s, _ := newStage(t, own, testShip(t, 2, "corvette", 1000, 0, "gen_hydrogen_basic", "turret_basic"))
	s.world.SetFire(2, 1)
	s.world.Tick(100 * time.Millisecond)
	alive, err := s.live.step(s.now)
	got := s.conn.take(t)
	if alive || err != nil || len(got) != 2 {
		t.Fatalf("alive=%v err=%v sent %v", alive, err, got)
	}
	d := got[1].GetObjectDestroyed()
	if d.GetObjectId() != s.live.contacts.ownNumber || d.SourceId != s.live.contacts.number(2) {
		t.Fatalf("want the own destruction with its cause, got %v", got[1])
	}
}

// TestDelayedConnectionLosesContacts: a client that holds up its session gets new
// numbers, since its ship may have lost the contacts meanwhile.
func TestDelayedConnectionLosesContacts(t *testing.T) {
	s, _ := newStage(t, observer(t), testShip(t, 2, "skiff", 1000, 0))
	before := s.live.contacts.number(2)
	s.now = s.now.Add(2 * time.Second)
	if k := kinds(s.step()); len(k) != 2 || k[0] != "object_leave" || k[1] != "object_enter" {
		t.Fatalf("want leave and enter, got %v", k)
	}
	if after := s.live.contacts.number(2); after == before || after == 0 {
		t.Fatalf("number %d became %d", before, after)
	}
}
