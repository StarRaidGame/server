package session

import (
	"sync"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
	"github.com/xuedi/starraid-server/internal/game"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// Fitting requests of one connection. The read goroutine leaves them here and the live
// loop answers them in its steps, so a flood costs a fixed amount of work per step.

const (
	// orderQueue is how many orders can wait. When it is full, the reader stops reading
	// the connection: an order is never dropped, a client that sends too many has to wait.
	orderQueue = 4
	// ordersPerStep is how many orders are carried out in one step.
	ordersPerStep = 2
	// catalogMinInterval is the shortest time between two answers with the catalogue. It
	// never changes while the server runs, so nobody needs it more often.
	catalogMinInterval = 2 * time.Second
)

type fittingRequests struct {
	orders chan any      // *pb.ApplyFitting without preview, or *pb.SwitchModule
	quit   chan struct{} // closed when the session ends

	slots         sync.Mutex
	preview       *pb.ApplyFitting // the newest one; older ones are out of date
	catalogWanted bool

	catalogSent time.Time // live loop only
}

func newFittingRequests() fittingRequests {
	return fittingRequests{orders: make(chan any, orderQueue), quit: make(chan struct{})}
}

// order hands over an order that must be carried out. Called by the read goroutine; it
// waits while the queue is full.
func (r *fittingRequests) order(o any) {
	select {
	case r.orders <- o:
	case <-r.quit:
	}
}

// requestPreview notes a preview, which replaces one that is still waiting. Called by the
// read goroutine.
func (r *fittingRequests) requestPreview(p *pb.ApplyFitting) {
	r.slots.Lock()
	defer r.slots.Unlock()
	r.preview = p
}

// requestCatalog notes that the client wants the catalogue. Called by the read goroutine.
func (r *fittingRequests) requestCatalog() {
	r.slots.Lock()
	defer r.slots.Unlock()
	r.catalogWanted = true
}

// takeSlots returns what is due now and forgets it.
func (r *fittingRequests) takeSlots(now time.Time) (preview *pb.ApplyFitting, catalogue bool) {
	r.slots.Lock()
	defer r.slots.Unlock()
	if len(r.orders) == 0 { // otherwise it might show the ship as it is before an older order
		preview, r.preview = r.preview, nil
	}
	if r.catalogWanted && now.Sub(r.catalogSent) >= catalogMinInterval {
		catalogue, r.catalogWanted, r.catalogSent = true, false, now
	}
	return preview, catalogue
}

// answerFitting carries out waiting orders and answers the newest preview and a request
// for the catalogue. What an order changes follows in the same step: SelfUpdate,
// SelfInfo, CargoUpdate and FittingAccess.
func (l *live) answerFitting(now time.Time) error {
	for range ordersPerStep {
		select {
		case o := <-l.orders:
			if err := l.carryOut(o); err != nil {
				return err
			}
		default:
		}
	}
	preview, catalogue := l.takeSlots(now)
	if preview != nil {
		if err := l.carryOut(preview); err != nil {
			return err
		}
	}
	if catalogue {
		return l.send(moduleCatalog())
	}
	return nil
}

// carryOut runs one ApplyFitting or SwitchModule and answers it. There is no answer if
// the own object is gone: the session is about to end.
func (l *live) carryOut(order any) error {
	var out game.FittingOutcome
	var ok bool
	result := &pb.FittingResult{}
	switch m := order.(type) {
	case *pb.ApplyFitting:
		var modules []game.WantedModule
		for _, f := range m.GetModules() {
			modules = append(modules, game.WantedModule{SlotKind: f.GetSlotKind(), SlotIndex: f.GetSlotIndex(), Key: f.GetTypeKey(), Off: !f.GetEnabled()})
		}
		var stored []game.StoredModule
		for _, s := range m.GetStored() {
			stored = append(stored, game.StoredModule{Key: s.GetTypeKey(), Quantity: s.GetQuantity()})
		}
		result.RequestId, result.Preview = m.GetRequestId(), m.GetPreview()
		out, ok = l.world.ApplyFitting(l.objID, modules, stored, m.GetPreview())
	case *pb.SwitchModule:
		result.RequestId = m.GetRequestId()
		out, ok = l.world.SwitchModule(l.objID, m.GetSlotKind(), m.GetSlotIndex(), m.GetEnabled())
	}
	if !ok {
		return nil
	}
	result.Applied = out.Applied
	for _, p := range out.Problems {
		result.Problems = append(result.Problems, &pb.FittingProblem{Kind: pb.FittingProblemKind(p.Kind), Blocking: p.Blocking,
			SlotKind: p.SlotKind, SlotIndex: uint32(p.SlotIndex), Amount: p.Amount})
	}
	if out.Info != nil {
		result.Info = pbInfo(*out.Info)
	}
	if out.Applied {
		l.own.sentAt = time.Time{} // the player waits for the new values
	}
	return l.send(result)
}

// moduleCatalog is the module catalogue as a message, built once.
var moduleCatalog = sync.OnceValue(func() *pb.ModuleCatalog {
	out := &pb.ModuleCatalog{}
	for _, m := range catalog.Modules {
		out.Modules = append(out.Modules, &pb.ModuleType{
			TypeKey: m.Key, Name: m.Name, Group: m.Group, Family: m.Family, Tier: pb.ModuleTier(m.Tier),
			SlotKind: m.SlotKind, SizeClass: m.SizeClass, Mass: m.Mass, Volume: m.Volume,
			Effects: pbEffects(game.ModuleEffects(m.Params)), Description: m.Description,
		})
	}
	return out
})
