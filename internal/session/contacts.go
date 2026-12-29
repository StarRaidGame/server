package session

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"sync"

	"github.com/xuedi/starraid-server/internal/game"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// contacts is what one connection was told about the objects around its ship, and
// the only place where object ids and the numbers the client knows meet. An object
// id must never be sent: it tells bots from players, and it would let a client
// recognise a ship that was lost from view.
//
// The numbers are random. Counting them up would show how the server orders its
// objects, and with that again which of them are bots.
//
// The live loop changes the table, the read goroutine looks numbers up.
type contacts struct {
	ownID     uint64
	ownNumber uint64

	mu       sync.Mutex
	byID     map[uint64]contact
	byNumber map[uint64]uint64 // contact number → object id
}

// contact is one known object: its number and what the client was last told.
type contact struct {
	number uint64
	sent   game.Contact
}

func newContacts(ownID uint64) *contacts {
	c := &contacts{ownID: ownID, byID: map[uint64]contact{}, byNumber: map[uint64]uint64{}}
	c.ownNumber = c.newNumber()
	return c
}

// newNumber returns an unused number. 32 bits keep the messages small; that a number
// from earlier in the same session comes up again is possible but does no harm.
func (c *contacts) newNumber() uint64 {
	for {
		n := uint64(rand.Uint32())
		if _, taken := c.byNumber[n]; n != 0 && n != c.ownNumber && !taken {
			return n
		}
	}
}

// object returns the id behind a contact number. ok is false for a number that was
// never given out as well as for a contact that was lost.
func (c *contacts) object(number uint64) (id uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok = c.byNumber[number]
	return id, ok
}

// number returns the number the client knows an object by, 0 if it knows none.
func (c *contacts) number(id uint64) uint64 {
	if id == c.ownID {
		return c.ownNumber
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byID[id].number
}

// levels returns the level of every contact, for the margin before one is lost.
func (c *contacts) levels() map[uint64]game.SensorLevel {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[uint64]game.SensorLevel, len(c.byID))
	for id, known := range c.byID {
		out[id] = known.sent.Level
	}
	return out
}

// update takes over what the ship sees now and returns what the client has to be told:
// new contacts, contacts about which something visible changed, and the numbers of
// lost ones. Each list is sorted by number, so its order means nothing.
func (c *contacts) update(seen []game.Contact) (enter, changed []contact, leave []uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := make(map[uint64]bool, len(seen))
	for _, s := range seen {
		live[s.ID] = true
		known, ok := c.byID[s.ID]
		switch {
		case !ok:
			known = contact{number: c.newNumber(), sent: s}
			c.byNumber[known.number] = s.ID
			enter = append(enter, known)
		case known.sent != s:
			known.sent = s
			changed = append(changed, known)
		default:
			continue
		}
		c.byID[s.ID] = known
	}
	for id, known := range c.byID {
		if !live[id] {
			leave = append(leave, known.number)
			delete(c.byID, id)
			delete(c.byNumber, known.number)
		}
	}
	byNumber := func(a, b contact) int { return cmp.Compare(a.number, b.number) }
	slices.SortFunc(enter, byNumber)
	slices.SortFunc(changed, byNumber)
	slices.Sort(leave)
	return enter, changed, leave
}

// forget drops all contacts and returns their numbers, sorted.
func (c *contacts) forget() (leave []uint64) {
	_, _, leave = c.update(nil)
	return leave
}

// report translates events for the client and drops those about objects it does not
// know. Hits come before destructions and are otherwise sorted by number: the world
// resolves shots in the order of object ids, which must not show.
func (c *contacts) report(events []game.Event) []any {
	type numbered struct {
		kind           game.EventKind
		target, source uint64
	}
	var known []numbered
	for _, e := range events {
		if target := c.number(e.TargetID); target != 0 {
			known = append(known, numbered{e.Kind, target, c.number(e.SourceID)})
		}
	}
	slices.SortFunc(known, func(a, b numbered) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.target, b.target), cmp.Compare(a.source, b.source))
	})
	var out []any
	for _, e := range known {
		switch e.kind {
		case game.EventDamaged:
			out = append(out, &pb.ObjectDamaged{ObjectId: e.target, SourceId: e.source})
		case game.EventDestroyed:
			out = append(out, &pb.ObjectDestroyed{ObjectId: e.target, SourceId: e.source})
		case game.EventScanned:
			out = append(out, &pb.ScanWarning{ObjectId: e.source})
		}
	}
	return out
}

// pbEnter and pbUpdate copy a contact as it is: what the sensor level hides is
// already empty (see game.Contact).
func pbEnter(k contact) *pb.ObjectEnter {
	s := k.sent
	return &pb.ObjectEnter{
		ObjectId: k.number, Position: &pb.Vec2{X: s.X, Y: s.Y}, Uncertainty: s.Uncertainty,
		Level: pb.SensorLevel(s.Level), TypeKey: s.TypeKey, SizeClass: s.SizeClass,
		Hull: pb.ConditionBand(s.Hull), Shield: pb.ConditionBand(s.Shield), Stats: pbContactStats(s),
	}
}

func pbUpdate(k contact) *pb.ObjectUpdate {
	s := k.sent
	return &pb.ObjectUpdate{
		ObjectId: k.number, Position: &pb.Vec2{X: s.X, Y: s.Y}, Uncertainty: s.Uncertainty,
		Level: pb.SensorLevel(s.Level), TypeKey: s.TypeKey, SizeClass: s.SizeClass,
		Hull: pb.ConditionBand(s.Hull), Shield: pb.ConditionBand(s.Shield), Stats: pbContactStats(s),
	}
}

func pbContactStats(s game.Contact) *pb.CombatStats {
	if !s.HasStats {
		return nil
	}
	return pbStats(s.Stats)
}
