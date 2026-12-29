// Package session drives a single connection through the StarRaid session
// lifecycle: version negotiation, authentication, then spawn/SelfAssign into a
// live session (see docs/protocol.md "Session lifecycle"). The path is identical
// for humans and bots. The live loop applies navigation intent and streams the
// authoritative results back — the controlled object's own position (SelfUpdate)
// plus the interest-managed neighbour set (ObjectEnter/Update/Leave).
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xuedi/starraid-server/internal/auth"
	"github.com/xuedi/starraid-server/internal/galaxy"
	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// World is the session's view of the authoritative world: it assigns a
// connecting client its controlled object, applies that client's navigation
// intent, exposes the object's current state, and releases it on disconnect.
// *game.World satisfies it; a fake is used in tests.
type World interface {
	SpawnFor() game.ObjectState
	Despawn(id uint64)
	SetTarget(id uint64, tx, ty int64)
	Stop(id uint64)
	Get(id uint64) (game.ObjectState, bool)
	// Observe returns what the object knows about its surroundings, and the events it
	// notices after a cursor. EventSeq is the cursor to start with.
	Observe(id uint64, held map[uint64]game.SensorLevel, tracked, cursor uint64) game.Observation
	EventSeq() uint64
	SetFire(id, targetID uint64)
	// Info/scan: complete own attributes and hold (pushed as SelfInfo/CargoUpdate,
	// answering only when they changed after the given revision) + a manual scan: its
	// start, which the target may notice, and its outcome.
	InfoSince(id, rev uint64) (game.ObjectInfo, uint64, bool)
	CargoSince(id, rev uint64) (game.CargoHold, uint64, bool)
	BeginScan(observerID, targetID uint64, now time.Time)
	Scan(observerID, targetID uint64) game.ScanReport
	// Fitting: a complete new one or its preview, and the switch of a single module.
	ApplyFitting(id uint64, modules []game.WantedModule, stored []game.StoredModule, preview bool) (game.FittingOutcome, bool)
	SwitchModule(id uint64, slotKind string, slotIndex uint32, on bool) (game.FittingOutcome, bool)
}

// SessionMetrics observes authenticated live sessions for telemetry (the /stats
// surface). *stats.Registry satisfies it structurally; a nil Deps.Metrics
// disables the hook (tests, or a server without the control surface).
type SessionMetrics interface {
	SessionStart()
	SessionEnd()
}

// Deps is the per-connection dependency set Handle needs.
type Deps struct {
	ProtocolVersion  uint32             // version this server speaks
	MinClientVersion uint32             // oldest client version still accepted
	Auth             auth.Authenticator // credential check (dev stub or DB-backed)
	World            World              // controlled-object spawn + navigation
	Galaxy           galaxy.Map         // full geography, answers MapRequest; filtered before sending
	HandshakeTimeout time.Duration      // read deadline covering hello+login
	Logger           *slog.Logger       // per-connection structured logging
	Metrics          SessionMetrics     // optional: live-session gauge for /stats (nil-safe)
}

// phase names for structured logging and protocol-error reporting.
const (
	phaseHello  = "await_hello"
	phaseLogin  = "await_login"
	phaseAuthed = "authenticated"
	phaseLive   = "live"
)

// stepInterval is how often the live session brings its client up to date. Matches
// the world tick rate (see game.World.Run).
const stepInterval = 100 * time.Millisecond

// writeTimeout ends a session whose client does not read.
const writeTimeout = 10 * time.Second

// selfInfoMinInterval is the shortest time between two SelfInfo messages. A value
// that changes on every tick is then sent at this pace, and the last one still
// arrives.
const selfInfoMinInterval = time.Second

// Handle runs the handshake state machine on conn. It returns when the
// handshake fails, the peer disconnects, or ctx is cancelled. It does not close
// conn — the caller owns the connection's lifetime.
//
// State machine: await_hello → (version check) → await_login → (authenticate) →
// authenticated. Any unexpected message for the current phase, or a version/
// credential rejection, ends the session after sending the appropriate result.
func Handle(ctx context.Context, conn net.Conn, deps Deps) {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	log = log.With("remote", conn.RemoteAddr().String())

	// One deadline covers the whole handshake so half-open connections that
	// never speak don't linger. Cancelling ctx also unblocks the reads below.
	if deps.HandshakeTimeout > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(deps.HandshakeTimeout))
	}
	stopCtx := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stopCtx()

	id, authedOK := handshake(conn, deps, log)
	if !authedOK {
		return
	}

	// Authenticated. Clear the handshake deadline and move into the live session.
	_ = conn.SetReadDeadline(time.Time{})
	log.Info("authenticated session", "phase", phaseAuthed, "account", id.AccountID)
	liveSession(ctx, conn, deps, id, log)
}

// liveSession resolves the client's controlled object — the one assigned at
// login (loaded from the DB), or a freshly spawned one when the identity carries
// none (dev/offline auth) — tells the client what it controls (SelfAssign) and
// its initial state (SelfUpdate), pushes ObjectEnter beacons for the neighbours
// it can perceive, then runs the live loop: navigation intent in (read loop) and
// authoritative state out (see live.step). A spawned object is despawned on
// disconnect; a DB-loaded object persists (the DB owns it).
func liveSession(ctx context.Context, conn net.Conn, deps Deps, id auth.Identity, log *slog.Logger) {
	if deps.Metrics != nil {
		deps.Metrics.SessionStart()
		defer deps.Metrics.SessionEnd()
	}
	objID := id.ObjectID
	st, ok := deps.World.Get(objID)
	spawned := false
	if objID == 0 || !ok {
		st = deps.World.SpawnFor()
		objID = st.ID
		spawned = true
		defer deps.World.Despawn(objID)
	}

	log = log.With("phase", phaseLive, "account", id.AccountID, "object_id", objID)
	log.Info("self assigned", "x", st.X, "y", st.Y, "spawned", spawned)

	conn = deadlineConn{conn}
	l := newLive(conn, deps.World, st)
	defer close(l.quit) // the reader may be waiting to hand over an order
	if err := l.begin(time.Now()); err != nil {
		log.Warn("write failed", "err", err)
		return
	}

	// Map requests flow from the read goroutine to the live loop below, which is the
	// only writer of conn. One pending request is enough: every reply is the whole map,
	// so the answer to it also answers any that arrive meanwhile.
	mapReqs := make(chan struct{}, 1)

	// Read loop: apply the client's navigation/combat intent until it disconnects.
	done := make(chan struct{})
	go func() {
		defer close(done)
		readCommands(conn, deps, l, mapReqs, log)
	}()

	ticker := time.NewTicker(stepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-mapReqs:
			err := sendServer(conn, pbGalaxyMap(deps.Galaxy))
			if errors.Is(err, wire.ErrFrameTooLarge) {
				// Nothing was written, so the stream is intact: the player loses the
				// map, not the session. The map then has to be sent in parts.
				log.Error("galaxy map does not fit one frame; request not answered", "err", err)
			} else if err != nil {
				log.Warn("write GalaxyMap failed", "err", err)
				return
			}
		case <-ticker.C:
			alive, err := l.step(time.Now())
			if err != nil {
				log.Warn("write failed", "err", err)
				return
			}
			if !alive {
				return
			}
		}
	}
}

// deadlineConn gives every write writeTimeout to complete.
type deadlineConn struct{ net.Conn }

func (c deadlineConn) Write(b []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

// ownInfo tracks what a connection was last told about its own object's attributes
// and hold, so both are sent again only when they changed.
type ownInfo struct {
	infoRev  uint64
	cargoRev uint64
	sent     *pb.SelfInfo // last SelfInfo sent, without its cargo; nil before the first
	sentAt   time.Time
}

// sync sends a SelfInfo and/or a CargoUpdate if there is something new. The first
// call sends both. Only the goroutine that writes conn may call it.
func (o *ownInfo) sync(conn net.Conn, world World, objID uint64, now time.Time) error {
	if o.sent == nil || now.Sub(o.sentAt) >= selfInfoMinInterval {
		if info, rev, ok := world.InfoSince(objID, o.infoRev); ok {
			o.infoRev = rev
			// Attributes can be re-derived to the same values. Cargo is left out of the
			// comparison because CargoUpdate reports it.
			attributes := pbInfo(info)
			attributes.Cargo, attributes.CargoUsedVolume = nil, 0
			if o.sent == nil || !proto.Equal(attributes, o.sent) {
				if err := sendServer(conn, pbInfo(info)); err != nil {
					return fmt.Errorf("SelfInfo: %w", err)
				}
				o.sent, o.sentAt = attributes, now
			}
		}
	}
	if hold, rev, ok := world.CargoSince(objID, o.cargoRev); ok {
		if err := sendServer(conn, pbCargoUpdate(hold)); err != nil {
			return fmt.Errorf("CargoUpdate: %w", err)
		}
		o.cargoRev = rev
	}
	return nil
}

// pbInfo converts the game attribute readout to its wire SelfInfo shape (reused
// for own info and — inside a ScanResult — a scanned contact). Withheld scan
// fields arrive zero/empty and read as "unknown" on the client.
func pbInfo(i game.ObjectInfo) *pb.SelfInfo {
	out := &pb.SelfInfo{
		Name: i.Name, TypeKey: i.TypeKey,
		Mass: i.Mass, MaxSpeed: i.MaxSpeed,
		PowerProduction: i.PowerProduction, PowerDraw: i.PowerDraw,
		ShieldCapacity: i.ShieldCapacity, ShieldRecharge: i.ShieldRecharge,
		Scanner: i.Scanner, Jammer: i.Jammer, SensorRange: i.SensorRange,
		Armour: i.Armour, EnergyCapacity: i.EnergyCapacity,
		Cargo:           pbCargo(i.Cargo),
		CargoUsedVolume: i.CargoUsedVolume, CargoCapacityVolume: i.CargoCapacityVolume,
	}
	for _, wep := range i.Weapons {
		out.Weapons = append(out.Weapons, &pb.WeaponInfo{
			Damage: wep.Damage, Range: wep.Range, Cooldown: wep.Cooldown, AmmoItem: wep.AmmoItem,
			Name: wep.Name, WeaponClass: wep.Class, EnergyPerShot: wep.EnergyPerShot,
		})
	}
	for _, m := range i.Modules {
		mod := &pb.ModuleInfo{
			TypeKey: m.Key, Name: m.Name, SlotKind: m.SlotKind, SlotIndex: uint32(m.SlotIndex),
			SizeClass: m.SizeClass, Mass: m.Mass, Running: m.Running,
			Tier: pb.ModuleTier(m.Tier), Enabled: m.Enabled, Effects: pbEffects(m.Effects),
		}
		out.Modules = append(out.Modules, mod)
	}
	for _, s := range i.Slots {
		out.Slots = append(out.Slots, &pb.SlotInfo{Kind: s.Kind, SizeClass: s.SizeClass, Count: uint32(s.Count)})
	}
	return out
}

func pbEffects(effects []game.ModuleEffect) (out []*pb.ModuleEffect) {
	for _, e := range effects {
		out = append(out, &pb.ModuleEffect{Key: e.Key, Value: e.Value})
	}
	return out
}

// pbCargo converts cargo stacks to their wire form.
func pbCargo(cargo []game.CargoInfo) []*pb.CargoInfo {
	var out []*pb.CargoInfo
	for _, c := range cargo {
		out = append(out, &pb.CargoInfo{
			Item: c.Item, Quantity: c.Quantity, Name: c.Name, UnitMass: c.UnitMass, UnitVolume: c.UnitVolume,
			Category: c.Category, Tier: pb.ModuleTier(c.Tier),
		})
	}
	return out
}

// pbCargoUpdate converts the content of the own hold to its wire form.
func pbCargoUpdate(h game.CargoHold) *pb.CargoUpdate {
	return &pb.CargoUpdate{Cargo: pbCargo(h.Cargo), UsedVolume: h.UsedVolume, CapacityVolume: h.CapacityVolume}
}

// pbScanResult converts a scan report to its wire form (level + gated info), for the
// contact number that was scanned.
func pbScanResult(number uint64, r game.ScanReport) *pb.ScanResult {
	out := &pb.ScanResult{ObjectId: number, Level: pb.ScanLevel(r.Level), Info: pbInfo(r.Info)}
	if r.Level >= game.ScanBasic {
		out.Stats = pbStats(r.Stats)
	}
	return out
}

// pbStats converts the game combat snapshot to its wire form.
func pbStats(s game.CombatStats) *pb.CombatStats {
	return &pb.CombatStats{
		Health: s.Health, MaxHealth: s.MaxHealth,
		Shield: s.Shield, MaxShield: s.MaxShield,
		Armour: s.Armour, MaxArmour: s.MaxArmour,
		Power: s.Power, MaxPower: s.MaxPower,
		Faction: s.Faction,
	}
}

// readCommands decodes client navigation/combat/scan intent and applies it to the
// controlled object, until a read error (typically disconnect) ends it. Navigation
// and fire go straight to the world; everything with a reply is left for the live loop
// (the sole conn writer). An unexpected message is logged and
// ignored rather than tearing down the session.
func readCommands(conn net.Conn, deps Deps, l *live, mapReqs chan<- struct{}, log *slog.Logger) {
	for {
		msg, err := wire.ReadClientMessage(conn)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) {
				log.Info("live read ended", "err", err)
			}
			return
		}
		switch m := msg.Msg.(type) {
		case *pb.ClientMessage_Move:
			if t := m.Move.GetTarget(); t != nil {
				deps.World.SetTarget(l.objID, t.GetX(), t.GetY())
			}
		case *pb.ClientMessage_Stop:
			deps.World.Stop(l.objID)
		case *pb.ClientMessage_Fire:
			// Engage the target (slot advisory — the single-turret loop fires all
			// ready weapons). target_id 0 ceases fire. Server decides hit/damage/death.
			l.fire(m.Fire.GetTargetId())
		case *pb.ClientMessage_Scan:
			l.requestScan(m.Scan.GetTargetId())
		case *pb.ClientMessage_MapRequest:
			// Never block the reader: if a request is already pending, its reply
			// serves this one too.
			select {
			case mapReqs <- struct{}{}:
			default:
			}
		case *pb.ClientMessage_ModuleCatalogRequest:
			l.requestCatalog()
		case *pb.ClientMessage_ApplyFitting:
			if m.ApplyFitting.GetPreview() {
				l.requestPreview(m.ApplyFitting)
			} else {
				l.order(m.ApplyFitting)
			}
		case *pb.ClientMessage_SwitchModule:
			l.order(m.SwitchModule)
		default:
			log.Warn("unexpected message in live session", "got", msgKind(msg))
		}
	}
}

// handshake performs version negotiation then login. It returns the
// authenticated identity and ok=true on success; on any failure it logs the
// outcome, sends the appropriate result message, and returns ok=false.
func handshake(conn net.Conn, deps Deps, log *slog.Logger) (auth.Identity, bool) {
	// --- await_hello → version check ---
	hello, ok := readClient(conn, log, phaseHello)
	if !ok {
		return auth.Identity{}, false
	}
	h := hello.GetHello()
	if h == nil {
		log.Warn("protocol error: expected Hello", "phase", phaseHello, "got", msgKind(hello))
		return auth.Identity{}, false
	}
	if h.ProtocolVersion < deps.MinClientVersion {
		log.Info("version rejected", "phase", phaseHello,
			"client_version", h.ProtocolVersion, "min_supported", deps.MinClientVersion)
		_ = sendServer(conn, &pb.VersionResult{Accepted: false, MinSupported: deps.MinClientVersion})
		return auth.Identity{}, false
	}
	if err := sendServer(conn, &pb.VersionResult{Accepted: true}); err != nil {
		log.Warn("write VersionResult failed", "phase", phaseHello, "err", err)
		return auth.Identity{}, false
	}

	// --- await_login → authenticate ---
	loginMsg, ok := readClient(conn, log, phaseLogin)
	if !ok {
		return auth.Identity{}, false
	}
	login := loginMsg.GetLogin()
	if login == nil {
		log.Warn("protocol error: expected LoginRequest", "phase", phaseLogin, "got", msgKind(loginMsg))
		return auth.Identity{}, false
	}
	id, err := deps.Auth.Authenticate(context.Background(), login.Username, login.Secret)
	if err != nil {
		reason := "invalid credentials"
		if !errors.Is(err, auth.ErrInvalidCredentials) {
			reason = "authentication unavailable"
			log.Error("authenticate failed", "phase", phaseLogin, "err", err)
		} else {
			log.Info("login rejected", "phase", phaseLogin, "username", login.Username)
		}
		_ = sendServer(conn, &pb.LoginResult{Ok: false, Reason: reason})
		return auth.Identity{}, false
	}
	if err := sendServer(conn, &pb.LoginResult{Ok: true}); err != nil {
		log.Warn("write LoginResult failed", "phase", phaseLogin, "err", err)
		return auth.Identity{}, false
	}
	return id, true
}

// readClient reads one ClientMessage, logging the cause on any read failure.
func readClient(conn net.Conn, log *slog.Logger, phase string) (*pb.ClientMessage, bool) {
	m, err := wire.ReadClientMessage(conn)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			log.Info("handshake timeout", "phase", phase)
		case errors.Is(err, io.EOF):
			log.Info("peer closed during handshake", "phase", phase)
		default:
			log.Warn("read failed", "phase", phase, "err", err)
		}
		return nil, false
	}
	return m, true
}

// sendServer wraps a server payload in a ServerMessage envelope and writes it.
func sendServer(conn net.Conn, payload any) error {
	msg := &pb.ServerMessage{}
	switch p := payload.(type) {
	case *pb.VersionResult:
		msg.Msg = &pb.ServerMessage_VersionResult{VersionResult: p}
	case *pb.LoginResult:
		msg.Msg = &pb.ServerMessage_LoginResult{LoginResult: p}
	case *pb.SelfAssign:
		msg.Msg = &pb.ServerMessage_SelfAssign{SelfAssign: p}
	case *pb.SelfUpdate:
		msg.Msg = &pb.ServerMessage_SelfUpdate{SelfUpdate: p}
	case *pb.ObjectEnter:
		msg.Msg = &pb.ServerMessage_ObjectEnter{ObjectEnter: p}
	case *pb.ObjectUpdate:
		msg.Msg = &pb.ServerMessage_ObjectUpdate{ObjectUpdate: p}
	case *pb.ObjectLeave:
		msg.Msg = &pb.ServerMessage_ObjectLeave{ObjectLeave: p}
	case *pb.ObjectDamaged:
		msg.Msg = &pb.ServerMessage_ObjectDamaged{ObjectDamaged: p}
	case *pb.ObjectDestroyed:
		msg.Msg = &pb.ServerMessage_ObjectDestroyed{ObjectDestroyed: p}
	case *pb.SelfInfo:
		msg.Msg = &pb.ServerMessage_SelfInfo{SelfInfo: p}
	case *pb.CargoUpdate:
		msg.Msg = &pb.ServerMessage_CargoUpdate{CargoUpdate: p}
	case *pb.ScanResult:
		msg.Msg = &pb.ServerMessage_ScanResult{ScanResult: p}
	case *pb.ScanStarted:
		msg.Msg = &pb.ServerMessage_ScanStarted{ScanStarted: p}
	case *pb.ScanWarning:
		msg.Msg = &pb.ServerMessage_ScanWarning{ScanWarning: p}
	case *pb.ModuleCatalog:
		msg.Msg = &pb.ServerMessage_ModuleCatalog{ModuleCatalog: p}
	case *pb.FittingResult:
		msg.Msg = &pb.ServerMessage_FittingResult{FittingResult: p}
	case *pb.FittingAccess:
		msg.Msg = &pb.ServerMessage_FittingAccess{FittingAccess: p}
	case *pb.GalaxyMap:
		msg.Msg = &pb.ServerMessage_GalaxyMap{GalaxyMap: p}
	default:
		return fmt.Errorf("session: unknown server payload %T", payload)
	}
	return wire.WriteServerMessage(conn, msg)
}

// msgKind returns a short description of which oneof arm is set, for logging.
func msgKind(m *pb.ClientMessage) string {
	switch m.Msg.(type) {
	case *pb.ClientMessage_Hello:
		return "Hello"
	case *pb.ClientMessage_Login:
		return "LoginRequest"
	case *pb.ClientMessage_Move:
		return "Move"
	case *pb.ClientMessage_Stop:
		return "Stop"
	case *pb.ClientMessage_Fire:
		return "FireWeapon"
	case *pb.ClientMessage_Scan:
		return "Scan"
	case *pb.ClientMessage_MapRequest:
		return "MapRequest"
	case *pb.ClientMessage_ModuleCatalogRequest:
		return "ModuleCatalogRequest"
	case *pb.ClientMessage_ApplyFitting:
		return "ApplyFitting"
	case *pb.ClientMessage_SwitchModule:
		return "SwitchModule"
	case nil:
		return "empty"
	default:
		return "unknown"
	}
}
