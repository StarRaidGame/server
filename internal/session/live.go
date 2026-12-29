package session

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/xuedi/starraid-server/internal/game"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// live is the state of one live session: what its client knows and is waiting for.
// step and the other methods that write belong to the live loop, which is the only
// writer of conn (the frame codec isn't safe for concurrent writes).
type live struct {
	conn     net.Conn
	world    World
	objID    uint64
	contacts *contacts

	stepped time.Time // last step

	self   game.ObjectState // as last sent
	own    ownInfo
	cursor uint64 // events up to here are done

	scan    *runningScan // nil = none
	tracked uint64       // object the last successful scan locked on, 0 = none

	// The scan the client asked for last and that is still to be started. Only the
	// latest counts, so a flood of requests costs one start per step.
	mu        sync.Mutex
	requested *uint64

	fittingRequests
	access *game.FittingAccess // as last sent, nil before the first
}

// maxStepGap is the longest time between two steps over which contacts are still the
// same. A client can delay the steps by not reading. Without this limit it could keep
// the numbers of ships that its own ship had lost in between.
const maxStepGap = time.Second

// runningScan is a manual scan in progress.
type runningScan struct {
	number, id uint64
	due        time.Time
}

func newLive(conn net.Conn, world World, st game.ObjectState) *live {
	return &live{
		conn: conn, world: world, objID: st.ID, self: st,
		contacts: newContacts(st.ID),
		cursor:   world.EventSeq(), // only what happens from now on

		fittingRequests: newFittingRequests(),
	}
}

// begin tells the client which object it controls and everything it sees.
func (l *live) begin(now time.Time) error {
	pos := &pb.Vec2{X: l.self.X, Y: l.self.Y}
	number := l.contacts.ownNumber
	if err := l.send(
		&pb.SelfAssign{ObjectId: number, Position: pos, TypeKey: l.self.TypeKey, Stats: pbStats(l.self.Stats)},
		l.selfUpdate(),
	); err != nil {
		return err
	}
	_, err := l.step(now)
	return err
}

// selfUpdate is the state of the own object as a message.
func (l *live) selfUpdate() *pb.SelfUpdate {
	return &pb.SelfUpdate{
		ObjectId: l.contacts.ownNumber, Position: &pb.Vec2{X: l.self.X, Y: l.self.Y},
		Stats: pbStats(l.self.Stats), Energy: l.self.Energy, MaxEnergy: l.self.MaxEnergy,
	}
}

// step brings the client up to date with the world. alive is false once the own
// object is gone and the client has been told.
func (l *live) step(now time.Time) (alive bool, err error) {
	if !l.stepped.IsZero() && now.Sub(l.stepped) > maxStepGap {
		for _, number := range l.contacts.forget() {
			if err := l.send(&pb.ObjectLeave{ObjectId: number}); err != nil {
				return true, err
			}
		}
	}
	l.stepped = now

	// Orders come first, so that everything below already shows their effect.
	if err := l.answerFitting(now); err != nil {
		return true, err
	}

	obs := l.world.Observe(l.objID, l.contacts.levels(), l.tracked, l.cursor)
	l.cursor = obs.Cursor
	if obs.Alive {
		if obs.Self != l.self {
			l.self = obs.Self
			if err := l.send(l.selfUpdate()); err != nil {
				return true, err
			}
		}
		if err := l.own.sync(l.conn, l.world, l.objID, now); err != nil {
			return true, err
		}
		if l.access == nil || *l.access != obs.Access {
			l.access = &obs.Access
			if err := l.send(&pb.FittingAccess{Allowed: obs.Access.Allowed, Reason: pb.FittingProblemKind(obs.Access.Reason)}); err != nil {
				return true, err
			}
		}
	}

	// Events come before the contacts, so a destruction arrives while the client still
	// knows the contact.
	if err := l.send(l.contacts.report(obs.Events)...); err != nil {
		return obs.Alive, err
	}
	if !obs.Alive {
		return false, nil
	}

	enter, changed, leave := l.contacts.update(obs.Contacts)
	var out []any
	if l.scan != nil && l.contacts.number(l.scan.id) != l.scan.number {
		out = append(out, l.endScan(game.ScanReport{}))
	}
	if l.contacts.number(l.tracked) == 0 {
		// A lost contact comes back as a new one, about which nothing is known.
		l.tracked = 0
	}
	for _, c := range enter {
		out = append(out, pbEnter(c))
	}
	for _, c := range changed {
		out = append(out, pbUpdate(c))
	}
	for _, number := range leave {
		out = append(out, &pb.ObjectLeave{ObjectId: number})
	}
	if l.scan != nil && !now.Before(l.scan.due) {
		out = append(out, l.endScan(l.world.Scan(l.objID, l.scan.id)))
	}
	if number, ok := l.takeRequest(); ok {
		out = append(out, l.startScan(number, now))
	}
	return true, l.send(out...)
}

// requestScan notes a scan for the next step. Called by the read goroutine.
func (l *live) requestScan(number uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requested = &number
}

func (l *live) takeRequest() (number uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.requested == nil {
		return 0, false
	}
	number, l.requested = *l.requested, nil
	return number, true
}

// startScan begins a scan and replaces a running one. A number the client does not
// know (any more) fails at once and leaves a running scan alone. The answer is the
// same whether the number is made up or belongs to a lost contact.
func (l *live) startScan(number uint64, now time.Time) any {
	id, ok := l.contacts.object(number)
	if number == l.contacts.ownNumber {
		id, ok = l.objID, true
	}
	if !ok {
		return pbScanResult(number, game.ScanReport{})
	}
	l.scan = &runningScan{number: number, id: id, due: now.Add(game.ScanDuration)}
	l.world.BeginScan(l.objID, id, now)
	return &pb.ScanStarted{ObjectId: number, DurationMs: uint32(game.ScanDuration.Milliseconds())}
}

// endScan finishes the running scan. A success moves the lock to its target; a
// failure ends the lock only if it was on the same one.
func (l *live) endScan(report game.ScanReport) any {
	scan := l.scan
	l.scan = nil
	if report.Level > game.ScanFailed && scan.id != l.objID {
		l.tracked = scan.id
	} else if report.Level == game.ScanFailed && l.tracked == scan.id {
		l.tracked = 0
	}
	return pbScanResult(scan.number, report)
}

// fire engages the contact with the given number; 0 ceases fire. Unknown numbers are
// ignored. If the contact is lost meanwhile, the world disengages. Called by the read
// goroutine.
func (l *live) fire(number uint64) {
	if number == 0 {
		l.world.SetFire(l.objID, 0)
	} else if id, ok := l.contacts.object(number); ok {
		l.world.SetFire(l.objID, id)
	}
}

func (l *live) send(messages ...any) error {
	for _, m := range messages {
		if err := sendServer(l.conn, m); err != nil {
			return fmt.Errorf("%T: %w", m, err)
		}
	}
	return nil
}
