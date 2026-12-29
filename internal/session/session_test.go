package session_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/auth"
	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/session"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// stepSlack covers that messages leave in steps and arrive a little later.
const stepSlack = 150 * time.Millisecond

// quietLogger discards log output so test runs stay clean.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func defaultDeps() session.Deps {
	return session.Deps{
		ProtocolVersion:  1,
		MinClientVersion: 1,
		Auth:             auth.Dev{User: "dev", Secret: "s3cr3t"},
		World:            game.New(),
		HandshakeTimeout: 2 * time.Second,
		Logger:           quietLogger(),
	}
}

// authenticate runs the full handshake+login over conn, asserting success.
func authenticate(t *testing.T, conn net.Conn) {
	t.Helper()
	sendHello(t, conn, 1)
	if vr := readServer(t, conn).GetVersionResult(); vr == nil || !vr.Accepted {
		t.Fatalf("want VersionResult{accepted}, got %+v", vr)
	}
	sendLogin(t, conn, "dev", "s3cr3t")
	if lr := readServer(t, conn).GetLoginResult(); lr == nil || !lr.Ok {
		t.Fatalf("want LoginResult{ok}, got %+v", lr)
	}
}

// serve starts a listener that runs session.Handle for each connection with the
// given deps, and returns the dial address plus a stop func.
func serve(t *testing.T, deps session.Deps) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				session.Handle(ctx, conn, deps)
			}()
		}
	}()
	return ln.Addr().String(), func() { cancel(); _ = ln.Close() }
}

func sendHello(t *testing.T, conn net.Conn, version uint32) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Hello{Hello: &pb.Hello{ProtocolVersion: version}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send Hello: %v", err)
	}
}

func sendLogin(t *testing.T, conn net.Conn, user, secret string) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Login{Login: &pb.LoginRequest{Username: user, Secret: secret}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send LoginRequest: %v", err)
	}
}

func sendMove(t *testing.T, conn net.Conn, x, y int64) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Move{Move: &pb.Move{Target: &pb.Vec2{X: x, Y: y}}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send Move: %v", err)
	}
}

func sendStop(t *testing.T, conn net.Conn) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Stop{Stop: &pb.Stop{}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send Stop: %v", err)
	}
}

func sendFire(t *testing.T, conn net.Conn, targetID uint64) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Fire{Fire: &pb.FireWeapon{TargetId: targetID}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send FireWeapon: %v", err)
	}
}

func sendScan(t *testing.T, conn net.Conn, targetID uint64) {
	t.Helper()
	msg := &pb.ClientMessage{Msg: &pb.ClientMessage_Scan{Scan: &pb.Scan{TargetId: targetID}}}
	if err := wire.WriteClientMessage(conn, msg); err != nil {
		t.Fatalf("send Scan: %v", err)
	}
}

// readEnter reads until the next ObjectEnter: how a client learns contact numbers.
func readEnter(t *testing.T, conn net.Conn) *pb.ObjectEnter {
	t.Helper()
	for range 100 {
		if oe := readServer(t, conn).GetObjectEnter(); oe != nil {
			return oe
		}
	}
	t.Fatalf("no ObjectEnter received")
	return nil
}

func readServer(t *testing.T, conn net.Conn) *pb.ServerMessage {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	m, err := wire.ReadServerMessage(conn)
	if err != nil {
		t.Fatalf("read ServerMessage: %v", err)
	}
	return m
}

func TestHappyPath(t *testing.T) {
	addr, stop := serve(t, defaultDeps())
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	authenticate(t, conn)

	// After auth the server assigns the controlled object and pushes its
	// initial state.
	sa := readServer(t, conn).GetSelfAssign()
	if sa == nil || sa.ObjectId == 0 || sa.Position == nil {
		t.Fatalf("want SelfAssign{object_id>0, position}, got %+v", sa)
	}
	su := readServer(t, conn).GetSelfUpdate()
	if su == nil || su.ObjectId != sa.ObjectId {
		t.Fatalf("want SelfUpdate for object %d, got %+v", sa.ObjectId, su)
	}
	// The complete own-attribute readout follows (SelfInfo). The dev spawn is an
	// armed skiff, so it carries a class, a positive mass/speed, and a weapon.
	si := readServer(t, conn).GetSelfInfo()
	if si == nil || si.TypeKey != "skiff" || si.Mass <= 0 || si.MaxSpeed <= 0 || len(si.Weapons) == 0 {
		t.Fatalf("want SelfInfo{skiff, mass>0, speed>0, weapons}, got %+v", si)
	}
	if cu := readServer(t, conn).GetCargoUpdate(); cu == nil || len(cu.Cargo) == 0 {
		t.Fatalf("want CargoUpdate with the ammunition, got %+v", cu)
	}
}

// TestNeighbourBeacons verifies that after SelfAssign/SelfUpdate the server
// pushes one ObjectEnter per perceived neighbour — both loaded objects sit at the
// origin, well within perception range of the spawned controlled object.
func TestNeighbourBeacons(t *testing.T) {
	w := game.New()
	w.Load([]game.Seed{
		{ID: 1, X: 100, Y: 0, TypeKey: "hauler"},
		{ID: 2, X: 0, Y: 100, TypeKey: "asteroid"},
	})
	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	authenticate(t, conn)

	if readServer(t, conn).GetSelfAssign() == nil {
		t.Fatalf("want SelfAssign")
	}
	if readServer(t, conn).GetSelfUpdate() == nil {
		t.Fatalf("want SelfUpdate")
	}
	if readServer(t, conn).GetSelfInfo() == nil {
		t.Fatalf("want SelfInfo")
	}
	if readServer(t, conn).GetCargoUpdate() == nil {
		t.Fatalf("want CargoUpdate")
	}

	if a := readServer(t, conn).GetFittingAccess(); a == nil || a.Allowed || a.Reason != pb.FittingProblemKind_FITTING_PROBLEM_KIND_NO_STATION {
		t.Fatalf("want FittingAccess, refused for want of a station, got %v", a)
	}

	// One ObjectEnter per pre-loaded neighbour (order not guaranteed); each
	// beacon carries the object's class key for client sprite selection.
	seen := map[string]uint64{}
	for i := 0; i < 2; i++ {
		oe := readServer(t, conn).GetObjectEnter()
		if oe == nil {
			t.Fatalf("want ObjectEnter (#%d)", i+1)
		}
		seen[oe.TypeKey] = oe.ObjectId
	}
	if seen["hauler"] == 0 || seen["asteroid"] == 0 || seen["hauler"] == seen["asteroid"] {
		t.Fatalf("want ObjectEnter for a hauler and an asteroid, got %v", seen)
	}
}

// TestControlledObjectDespawnsOnDisconnect verifies the assigned object exists
// while the connection is live and is removed once it drops.
func TestControlledObjectDespawnsOnDisconnect(t *testing.T) {
	w := game.New()
	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	authenticate(t, conn)
	if readServer(t, conn).GetSelfAssign() == nil {
		t.Fatalf("want SelfAssign")
	}

	waitForCount(t, w, 1) // object present while connected
	_ = conn.Close()
	waitForCount(t, w, 0) // despawned after disconnect
}

// TestMovement drives the controlled object with Move/Stop and verifies the
// SelfUpdate stream advances toward the target then halts after Stop. The world
// tick loop must run for motion to happen.
func TestMovement(t *testing.T) {
	w := game.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	authenticate(t, conn)
	if readServer(t, conn).GetSelfAssign() == nil {
		t.Fatalf("want SelfAssign")
	}
	if su := readServer(t, conn).GetSelfUpdate(); su == nil || su.Position.GetX() != 0 {
		t.Fatalf("want initial SelfUpdate at origin, got %+v", su)
	}
	if readServer(t, conn).GetSelfInfo() == nil {
		t.Fatalf("want SelfInfo after the initial SelfUpdate")
	}
	if readServer(t, conn).GetCargoUpdate() == nil {
		t.Fatalf("want CargoUpdate after SelfInfo")
	}
	if readServer(t, conn).GetFittingAccess() == nil {
		t.Fatalf("want FittingAccess after CargoUpdate")
	}

	// Move far along +x so it keeps moving; updates should advance X, hold Y=0.
	sendMove(t, conn, 1_000_000, 0)
	var prevX int64 = -1
	for i := 0; i < 3; i++ {
		su := readServer(t, conn).GetSelfUpdate()
		if su == nil {
			t.Fatalf("want SelfUpdate while moving, got non-self message")
		}
		if su.Position.GetX() <= prevX {
			t.Fatalf("position not advancing: prevX=%d, got X=%d", prevX, su.Position.GetX())
		}
		if su.Position.GetY() != 0 {
			t.Fatalf("want Y=0 moving along +x, got %d", su.Position.GetY())
		}
		prevX = su.Position.GetX()
	}

	// Stop, then drain any in-flight update; updates must then cease entirely.
	sendStop(t, conn)
	drainUntilQuiet(t, conn)
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if _, err := wire.ReadServerMessage(conn); err == nil {
		t.Fatalf("received a SelfUpdate after Stop — object still moving")
	} else if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("want read deadline after Stop, got %v", err)
	}
}

// drainUntilQuiet reads SelfUpdates until a read times out (no more arrive),
// absorbing any updates already in flight when Stop was sent.
func drainUntilQuiet(t *testing.T, conn net.Conn) {
	t.Helper()
	for {
		_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
		if _, err := wire.ReadServerMessage(conn); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return
			}
			t.Fatalf("drain read: %v", err)
		}
	}
}

// waitForCount polls w.Count() until it equals want or a deadline passes.
func waitForCount(t *testing.T, w *game.World, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if w.Count() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("world object count = %d, want %d", w.Count(), want)
}

// TestFireWeaponDamagesAndDestroys drives the full combat wire: a client sends
// FireWeapon at a soft neighbour and reads the resulting ObjectDamaged then
// ObjectDestroyed off the wire — proving the fire handler sets intent, the tick
// resolves it, and the combat outbox drains to the connection.
func TestFireWeaponDamagesAndDestroys(t *testing.T) {
	w := game.New()
	w.SetRNG(func() float64 { return 0 }) // deterministic: every shot hits
	w.SetSpawnLoadout(0)                  // with a cannon
	// A soft, weaponless target near the origin that the skiff destroys in a couple of
	// shots.
	health := int64(150)
	w.Load([]game.Seed{{ID: 1, X: 100, Y: 0, TypeKey: "asteroid", Health: &health}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	authenticate(t, conn)

	sa := readServer(t, conn).GetSelfAssign()
	if sa == nil {
		t.Fatalf("want SelfAssign")
	}
	if sa.Stats == nil || sa.Stats.MaxHealth <= 0 {
		t.Fatalf("SelfAssign should carry combat stats, got %+v", sa.Stats)
	}

	target := readEnter(t, conn).ObjectId
	sendFire(t, conn, target)

	// Scan the stream for the combat events (interleaved with Self/Object beacons).
	sawDamaged := false
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		m := readServer(t, conn)
		if od := m.GetObjectDamaged(); od != nil && od.ObjectId == target {
			sawDamaged = true
			if od.SourceId != sa.ObjectId {
				t.Fatalf("ObjectDamaged source: want killer %d, got %d", sa.ObjectId, od.SourceId)
			}
		}
		if od := m.GetObjectDestroyed(); od != nil && od.ObjectId == target {
			if !sawDamaged {
				t.Fatalf("ObjectDestroyed arrived before any ObjectDamaged")
			}
			if od.SourceId != sa.ObjectId {
				t.Fatalf("ObjectDestroyed source: want killer %d, got %d", sa.ObjectId, od.SourceId)
			}
			return // success
		}
	}
	t.Fatalf("target not destroyed within deadline (sawDamaged=%v)", sawDamaged)
}

// TestScanReturnsGatedResult drives the scan wire: a client sends Scan at a nearby
// named neighbour and reads the ScanStarted and, after the scan time, the ScanResult —
// proving the read goroutine forwards the intent, the world gates the readout, and the
// reply is serialized through the sole conn writer.
func TestScanReturnsGatedResult(t *testing.T) {
	w := game.New()
	// A named neighbour near the origin — within scan range of the dev spawn (which
	// carries a sensor), un-jammed, so the scan is FULL.
	w.Load([]game.Seed{{ID: 1, X: 100, Y: 0, Name: "Marauder", TypeKey: "corvette"}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deps := defaultDeps()
	deps.World = w
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	authenticate(t, conn)
	if readServer(t, conn).GetSelfAssign() == nil {
		t.Fatalf("want SelfAssign")
	}

	target := readEnter(t, conn).ObjectId
	sendScan(t, conn, target)
	started := time.Time{}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		m := readServer(t, conn)
		if ss := m.GetScanStarted(); ss != nil {
			if ss.ObjectId != target || ss.DurationMs != uint32(game.ScanDuration.Milliseconds()) {
				t.Fatalf("ScanStarted: got %v", ss)
			}
			started = time.Now()
		}
		sr := m.GetScanResult()
		if sr == nil {
			continue // Self/Object beacons interleave with the reply
		}
		if sr.ObjectId != target {
			t.Fatalf("ScanResult object: want %d, got %d", target, sr.ObjectId)
		}
		if started.IsZero() || time.Since(started) < game.ScanDuration-stepSlack {
			t.Fatalf("ScanResult came before the scan time was over")
		}
		if sr.Stats.GetMaxHealth() <= 0 {
			t.Fatalf("a full scan should carry the exact condition")
		}
		if sr.Level != pb.ScanLevel_SCAN_LEVEL_FULL {
			t.Fatalf("near un-jammed contact should scan FULL, got %v", sr.Level)
		}
		if sr.Info.GetName() != "Marauder" {
			t.Fatalf("a full scan should reveal the name, got %q", sr.Info.GetName())
		}
		return
	}
	t.Fatalf("no ScanResult within deadline")
}

func TestVersionTooOld(t *testing.T) {
	addr, stop := serve(t, defaultDeps())
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	sendHello(t, conn, 0) // below MinClientVersion of 1
	vr := readServer(t, conn).GetVersionResult()
	if vr == nil || vr.Accepted {
		t.Fatalf("want VersionResult{accepted:false}, got %+v", vr)
	}
	if vr.MinSupported != 1 {
		t.Fatalf("want min_supported=1, got %d", vr.MinSupported)
	}
	// Connection must close without ever accepting a login.
	expectClosed(t, conn)
}

func TestBadCredentials(t *testing.T) {
	addr, stop := serve(t, defaultDeps())
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	sendHello(t, conn, 1)
	if vr := readServer(t, conn).GetVersionResult(); vr == nil || !vr.Accepted {
		t.Fatalf("want VersionResult{accepted}, got %+v", vr)
	}

	sendLogin(t, conn, "dev", "wrong")
	lr := readServer(t, conn).GetLoginResult()
	if lr == nil || lr.Ok {
		t.Fatalf("want LoginResult{ok:false}, got %+v", lr)
	}
	if lr.Reason == "" {
		t.Fatalf("want a non-empty rejection reason")
	}
	expectClosed(t, conn)
}

func TestHandshakeTimeout(t *testing.T) {
	deps := defaultDeps()
	deps.HandshakeTimeout = 150 * time.Millisecond
	addr, stop := serve(t, deps)
	defer stop()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Send no Hello. The server must close the connection after the timeout.
	expectClosed(t, conn)
}

// expectClosed asserts the server closes its side: a read returns EOF (or a
// connection-reset error) rather than data, within a generous deadline.
func expectClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := wire.ReadServerMessage(conn)
	if err == nil {
		t.Fatalf("expected connection to be closed, but read a message")
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("connection not closed within deadline")
	}
}
