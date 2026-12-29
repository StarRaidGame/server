package session_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xuedi/starraid-server/internal/galaxy"
	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/session"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// secret marks every unlisted name in testGalaxy, so a leak anywhere in the
// encoded reply can be found by searching its bytes.
const secret = "SECRET"

func testGalaxy() galaxy.Map {
	return galaxy.Map{
		Sectors: []galaxy.Sector{
			{ID: 1, Name: "Start", X: -4_109_000_000, Y: -1_086_000_000, CommonKnowledge: true},
			{ID: 2, Name: "Next", X: -4_009_000_000, Y: -1_086_000_000, Danger: 3, FactionKey: "reds", CommonKnowledge: true},
			{ID: 3, Name: secret + " sector", X: 5, Y: 5, Danger: 9},
		},
		Gates: []galaxy.Gate{
			{ID: 1, SectorAID: 1, SectorBID: 2, AX: -4_108_940_000, AY: -1_086_000_000, BX: -4_009_060_000, BY: -1_086_000_000},
			{ID: 2, SectorAID: 2, SectorBID: 3},
		},
		Features: []galaxy.Feature{
			{ID: 1, SectorID: 1, Kind: "asteroid_field", Name: "Field", X: -4_109_000_100, Y: -1_086_000_200, Radius: 7000, Richness: 6, CommonKnowledge: true},
			{ID: 2, SectorID: 1, Kind: "asteroid_field", Name: secret + " field", Richness: 8},
			{ID: 3, SectorID: 3, Kind: "station", Name: secret + " station", CommonKnowledge: true},
		},
	}
}

// dialLive connects and authenticates against a server with the given geography,
// with the world ticking.
func dialLive(t *testing.T, m galaxy.Map) net.Conn {
	t.Helper()
	w := game.New()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	deps := defaultDeps()
	deps.World = w
	deps.Galaxy = m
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

func sendMapRequest(t *testing.T, conn net.Conn) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_MapRequest{MapRequest: &pb.MapRequest{}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send MapRequest: %v", err)
	}
}

// readMap reads until a GalaxyMap arrives, skipping interleaved beacons.
func readMap(t *testing.T, conn net.Conn) *pb.GalaxyMap {
	t.Helper()
	for i := 0; i < 100; i++ {
		if gm := readServer(t, conn).GetGalaxyMap(); gm != nil {
			return gm
		}
	}
	t.Fatalf("no GalaxyMap received")
	return nil
}

func TestMapRequestReturnsOnlyCommonKnowledge(t *testing.T) {
	conn := dialLive(t, testGalaxy())
	sendMapRequest(t, conn)
	got := readMap(t, conn)

	want := &pb.GalaxyMap{
		Shape: &pb.GalaxyShape{Radius: galaxy.Radius, ArmCount: galaxy.ArmCount, Twist: galaxy.Twist, Rotation: galaxy.Rotation},
		Sectors: []*pb.MapSector{
			{Id: 1, Name: "Start", Position: &pb.Vec2{X: -4_109_000_000, Y: -1_086_000_000}},
			{Id: 2, Name: "Next", Position: &pb.Vec2{X: -4_009_000_000, Y: -1_086_000_000}, Danger: 3, FactionKey: "reds"},
		},
		Gates: []*pb.MapGate{{
			Id: 1, SectorAId: 1, SectorBId: 2,
			PositionA: &pb.Vec2{X: -4_108_940_000, Y: -1_086_000_000}, PositionB: &pb.Vec2{X: -4_009_060_000, Y: -1_086_000_000},
		}},
		Features: []*pb.MapFeature{{
			Id: 1, SectorId: 1, Kind: "asteroid_field", Name: "Field",
			Position: &pb.Vec2{X: -4_109_000_100, Y: -1_086_000_200}, Radius: 7000, Richness: 6,
		}},
	}
	if !proto.Equal(got, want) {
		t.Fatalf("GalaxyMap:\n got %v\nwant %v", got, want)
	}

	// Belt and braces: no unlisted name anywhere in the bytes that were sent.
	raw, err := proto.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("an unlisted entry was sent to the client")
	}
}

// TestMapRequestSpam floods the server while reading nothing. The reader must keep
// going: a Move sent after the flood still takes effect.
func TestMapRequestSpam(t *testing.T) {
	conn := dialLive(t, testGalaxy())
	const n = 20000
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i < n; i++ {
		sendMapRequest(t, conn)
	}
	sendMove(t, conn, 1_000_000, 0)

	maps := 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m := readServer(t, conn)
		if m.GetGalaxyMap() != nil {
			maps++
		}
		if m.GetSelfUpdate().GetPosition().GetX() > 0 {
			if maps == 0 {
				t.Fatalf("flood was never answered")
			}
			t.Logf("%d requests, %d replies before the move showed", n, maps)
			return
		}
	}
	t.Fatalf("the ship never moved: the reader is stuck behind the map requests")
}

// TestMapTooLargeKeepsSession: a map over the frame limit is not sent, but the
// player keeps playing.
func TestMapTooLargeKeepsSession(t *testing.T) {
	var big galaxy.Map
	name := strings.Repeat("x", 100)
	for i := 0; i < 12000; i++ {
		big.Sectors = append(big.Sectors, galaxy.Sector{ID: uint64(i + 1), Name: name, CommonKnowledge: true})
	}
	if size := session.GalaxyMapSize(big); size <= wire.MaxFrameSize {
		t.Fatalf("test map should exceed the frame limit, got %d bytes", size)
	}

	conn := dialLive(t, big)
	sendMapRequest(t, conn)
	sendMove(t, conn, 1_000_000, 0)
	for i := 0; i < 50; i++ {
		m := readServer(t, conn)
		if m.GetGalaxyMap() != nil {
			t.Fatalf("an oversized map was sent")
		}
		if m.GetSelfUpdate().GetPosition().GetX() > 100 {
			return
		}
	}
	t.Fatalf("the ship never moved after an oversized map request")
}
