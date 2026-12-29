package session

import (
	"testing"

	"github.com/xuedi/starraid-server/internal/game"
)

// TestContactsUpdate pins the enter/update/leave diff the live loop streams as the
// set of contacts changes.
func TestContactsUpdate(t *testing.T) {
	c := newContacts(99)

	// First sight: every contact enters, under numbers of its own.
	hauler := game.Contact{ID: 1, Level: game.SensorIdentified, TypeKey: "hauler"}
	asteroid := game.Contact{ID: 2, Level: game.SensorIdentified, X: 5, Y: 5, TypeKey: "asteroid"}
	enter, changed, leave := c.update([]game.Contact{hauler, asteroid})
	if len(enter) != 2 || len(changed) != 0 || len(leave) != 0 {
		t.Fatalf("first sight: want 2 enter/0 update/0 leave, got %d/%d/%d", len(enter), len(changed), len(leave))
	}
	first, second := c.number(1), c.number(2)
	if first == 0 || second == 0 || first == second || first == c.ownNumber || second == c.ownNumber {
		t.Fatalf("contact numbers must be distinct, got %d, %d and own %d", first, second, c.ownNumber)
	}
	if id, ok := c.object(first); !ok || id != 1 {
		t.Fatalf("number %d: want object 1, got %d %v", first, id, ok)
	}

	// Nothing visible changed: no messages.
	if enter, changed, leave = c.update([]game.Contact{asteroid, hauler}); len(enter)+len(changed)+len(leave) != 0 {
		t.Fatalf("unchanged: want no events, got %d/%d/%d", len(enter), len(changed), len(leave))
	}

	// One is hit without moving, the other is lost.
	hauler.Hull = game.BandDamaged
	enter, changed, leave = c.update([]game.Contact{hauler})
	if len(enter) != 0 || len(changed) != 1 || changed[0].number != first || changed[0].sent.Hull != game.BandDamaged {
		t.Fatalf("want an update for %d, got enter %+v update %+v", first, enter, changed)
	}
	if len(leave) != 1 || leave[0] != second {
		t.Fatalf("want leave for %d, got %v", second, leave)
	}
	if _, ok := c.object(second); ok || c.number(2) != 0 {
		t.Fatalf("a lost contact must not be reachable any more")
	}

	// It comes back as somebody new.
	if enter, _, _ = c.update([]game.Contact{hauler, asteroid}); len(enter) != 1 || enter[0].number == second {
		t.Fatalf("want a new number for a contact that came back, got %+v (was %d)", enter, second)
	}

	if leave = c.forget(); len(leave) != 2 || len(c.levels()) != 0 {
		t.Fatalf("forget: want both to leave, got %v", leave)
	}
}

// TestOrderHidesObjectIDs: the order of messages must not follow the object ids, or it
// would tell a bot (whose ids start at 2^48) from a player.
func TestOrderHidesObjectIDs(t *testing.T) {
	const n = 40
	var seen []game.Contact
	var events []game.Event
	for i := range uint64(n) {
		seen = append(seen, game.Contact{ID: i + 1, Level: game.SensorContact})
		events = append(events, game.Event{Kind: game.EventDamaged, TargetID: i + 1, SourceID: 0})
	}
	c := newContacts(99)
	inOrder := func(ids []uint64) bool {
		for i := range ids[1:] {
			if ids[i+1] < ids[i] {
				return false
			}
		}
		return true
	}
	ids := func(list []contact) (out []uint64) {
		for _, k := range list {
			out = append(out, k.sent.ID)
		}
		return out
	}
	enter, _, _ := c.update(seen)
	if inOrder(ids(enter)) {
		t.Errorf("enters are in the order of object ids")
	}
	for i := range seen {
		seen[i].X++
	}
	_, changed, _ := c.update(seen)
	if inOrder(ids(changed)) {
		t.Errorf("updates are in the order of object ids")
	}
	var hit []uint64
	for _, m := range c.report(events) {
		id, _ := c.object(m.(interface{ GetObjectId() uint64 }).GetObjectId())
		hit = append(hit, id)
	}
	if len(hit) != n || inOrder(hit) {
		t.Errorf("events are in the order of object ids")
	}
}
