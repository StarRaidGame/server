package game

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// StateWriter persists server-authoritative live state back to the datastore
// (PostgreSQL). *db.Pool satisfies it structurally; a fake is used in tests. All
// calls run OFF the tick loop (a separate writer goroutine, see runWriter) so a
// slow write never stalls the simulation (docs/server.md, docs/database.md).
type StateWriter interface {
	// SaveObject writes one object completely or not at all. It must not create an
	// object that is not there, and returns ErrObjectGone for it.
	SaveObject(ctx context.Context, s SavedObject) error
	DeleteObject(ctx context.Context, id uint64) error
}

// ErrObjectGone says that the row of an object does not exist any more. Somebody else
// deleted it, normally the admin seed, which replaces its objects by new ones with new
// ids while the server still flies the old ones.
var ErrObjectGone = errors.New("game: the object has no row any more")

// SavedObject is what is saved of an object.
type SavedObject struct {
	ID                     uint64
	X, Y                   int64
	Health, Shield, Armour int64
	// Cargo and Modules are nil if they did not change since the last time. Otherwise they
	// are complete: whatever is not listed is gone.
	Cargo   *[]SavedCargo
	Modules *[]SavedModule
}

// SavedCargo is a stack in the hold; Spare says that Key names a module, not an item.
type SavedCargo struct {
	Key      string
	Spare    bool
	Quantity int64
}

// SavedModule is an installed module.
type SavedModule struct {
	Key       string
	SlotKind  string
	SlotIndex int
	Off       bool
}

// SetWriter attaches the persistence writer (nil disables write-back — the
// default for tests/dev). Call once at startup, before Run.
func (w *World) SetWriter(writer StateWriter) { w.writer = writer }

// flushInterval is the placeholder write-back cadence (docs/server.md §5 flush
// cadence = TBD). Slow relative to the tick so dirty state coalesces into few
// writes; the writer runs off the tick loop so this never stalls the simulation. A refit
// is saved at once.
const flushInterval = 2 * time.Second

// writeTimeout bounds a single write, so a database that hangs delays the others but
// does not stop them for good.
const writeTimeout = 5 * time.Second

// runWriter periodically flushes dirty state to the datastore on its OWN
// goroutine, so a slow DB write never blocks the tick loop. A final best-effort
// flush runs on shutdown.
func (w *World) runWriter(ctx context.Context) {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	slog.Info("world writer started", "interval", flushInterval)
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.Background(), 2*writeTimeout)
			w.flushState(last) // final flush (best-effort)
			cancel()
			slog.Info("world writer stopped")
			return
		case <-t.C:
		case <-w.saveNow:
		}
		// Not ctx: a shutdown should not break off a write that is under way.
		w.flushState(context.Background())
	}
}

// requestSave makes the writer run now instead of at its next turn.
func (w *World) requestSave() {
	select {
	case w.saveNow <- struct{}{}:
	default: // already asked for
	}
}

// saved is the state to write of o. Values are copied, since the write runs without the
// lock. Caller holds w.mu.
func (o *Object) saved() SavedObject {
	s := SavedObject{ID: o.ID, X: round(o.x), Y: round(o.y),
		// Rounding down to 0 would bring back a destroyed ship.
		Health: max(round(o.health), 1), Shield: round(o.shield), Armour: round(o.armour)}
	if o.cargoRev != o.savedCargo {
		cargo := []SavedCargo{}
		for _, c := range o.cargo {
			i := slices.IndexFunc(cargo, func(s SavedCargo) bool { return s.Key == c.Item && s.Spare == (c.Category == categoryModule) })
			switch {
			case c.Quantity <= 0:
			case i >= 0:
				cargo[i].Quantity += c.Quantity
			default:
				cargo = append(cargo, SavedCargo{Key: c.Item, Spare: c.Category == categoryModule, Quantity: c.Quantity})
			}
		}
		s.Cargo = &cargo
	}
	if o.fittingRev != o.savedFitting {
		modules := []SavedModule{}
		for _, m := range o.modules {
			modules = append(modules, SavedModule{Key: m.Key, SlotKind: m.SlotKind, SlotIndex: m.SlotIndex, Off: m.Off})
		}
		s.Modules = &modules
	}
	return s
}

// flushState writes every changed, DB-backed object and removes the rows of destroyed
// ones. What to write is copied UNDER the lock (fast); the DB I/O runs unlocked so the
// tick loop is never blocked. What fails stays marked and is tried again next time.
//
// Only one goroutine may call it at a time. The order then keeps a destroyed object from
// coming back: a write of it that is still under way ends before its row is deleted.
func (w *World) flushState(ctx context.Context) {
	if w.writer == nil {
		return
	}
	type job struct {
		o              *Object
		state          SavedObject
		cargo, fitting uint64
	}
	w.mu.Lock()
	var jobs []job
	for _, o := range w.objects {
		if o.persistent && o.dirty {
			jobs = append(jobs, job{o, o.saved(), o.cargoRev, o.fittingRev})
			o.dirty = false
		}
	}
	w.mu.Unlock()

	for _, j := range jobs {
		err := w.write(ctx, func(ctx context.Context) error { return w.writer.SaveObject(ctx, j.state) })
		w.mu.Lock()
		switch {
		case err == nil:
			j.o.savedCargo, j.o.savedFitting = j.cargo, j.fitting
		case errors.Is(err, ErrObjectGone):
			slog.Warn("object was deleted from the database; it is not saved any more", "id", j.o.ID)
			j.o.persistent = false
		default:
			slog.Warn("state flush failed, will be retried", "id", j.o.ID, "err", err)
			j.o.dirty = true
		}
		w.mu.Unlock()
	}

	// Collected only now, so that an object destroyed during the writes above goes, too.
	w.mu.Lock()
	var deletes []uint64
	for id := range w.pendingDeletes {
		deletes = append(deletes, id)
	}
	w.mu.Unlock()
	for _, id := range deletes {
		if err := w.write(ctx, func(ctx context.Context) error { return w.writer.DeleteObject(ctx, id) }); err != nil {
			slog.Warn("object delete flush failed, will be retried", "id", id, "err", err)
			continue
		}
		w.mu.Lock()
		delete(w.pendingDeletes, id)
		w.mu.Unlock()
	}
}

func (w *World) write(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return f(ctx)
}

// plating is the armour of all plates when they are new, running or not.
func plating(modules []Module) (sum float64) {
	for _, m := range modules {
		sum += m.Params.Armour
	}
	return sum
}
