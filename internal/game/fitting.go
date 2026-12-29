package game

import (
	"slices"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// Fitting a ship (docs/modules.md). refitted and checkFitting are pure: from an object
// and a wish they work out the object as it would be and what speaks against it. The
// preview and the real change both take their answer from there, so they cannot differ.

// Rules of place and time. PLACEHOLDER numbers.
const (
	// refitRange is how close a station has to be.
	refitRange = 2500.0
	// refitPeace is how long the ship must not have fired or been hit.
	refitPeace = 10 * time.Second
)

// Limits on what a client may ask for. No honest wish comes near them, and they keep the
// sums below far away from an overflow.
const (
	maxFittedModules  = 64
	maxStoredStacks   = 256
	maxStoredQuantity = 100_000
)

// FittingProblemKind says what is wrong with a wanted fitting (mirrors the wire enum).
type FittingProblemKind uint8

const (
	ProblemNone         FittingProblemKind = 0
	ProblemNoStation    FittingProblemKind = 1
	ProblemInCombat     FittingProblemKind = 2 // Amount = seconds to wait
	ProblemPower        FittingProblemKind = 3 // Amount = missing power
	ProblemHold         FittingProblemKind = 4 // Amount = missing volume
	ProblemSlotTooSmall FittingProblemKind = 5
	ProblemWrongSlot    FittingProblemKind = 6
	ProblemInvalid      FittingProblemKind = 7
	// Warnings: the fitting is possible.
	ProblemNoThrust FittingProblemKind = 20
	ProblemNoAmmo   FittingProblemKind = 21
	ProblemNoSensor FittingProblemKind = 22
)

// FittingProblem is one thing that speaks against a fitting. SlotKind "" = the whole ship.
type FittingProblem struct {
	Kind      FittingProblemKind
	Blocking  bool
	SlotKind  string
	SlotIndex int
	Amount    float64
}

// WantedModule is a module in a slot, as asked for by a client. Nothing in it is checked.
type WantedModule struct {
	SlotKind  string
	SlotIndex uint32
	Key       string
	Off       bool
}

// StoredModule is a stack of spare modules a client wants in the hold. Unchecked, too.
type StoredModule struct {
	Key      string
	Quantity int64
}

// FittingOutcome answers a wanted fitting or a switch. Info is the ship as it would be,
// or now is; nil if the fitting is impossible.
type FittingOutcome struct {
	Applied  bool
	Problems []FittingProblem
	Info     *ObjectInfo
}

// FittingAccess tells whether an object can be refitted here and now. Reason is
// ProblemNoStation or ProblemInCombat if not.
type FittingAccess struct {
	Allowed bool
	Reason  FittingProblemKind
}

// ApplyFitting works out a complete new fitting for the object, and makes the change
// unless it is only a preview or something speaks against it. ok is false if the object
// is gone. Safe for concurrent use.
func (w *World) ApplyFitting(id uint64, modules []WantedModule, stored []StoredModule, preview bool) (out FittingOutcome, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	o, ok := w.objects[id]
	if !ok {
		return FittingOutcome{}, false
	}
	if !w.nearStation(o) {
		out.Problems = append(out.Problems, FittingProblem{Kind: ProblemNoStation, Blocking: true})
	}
	if wait := w.combatWait(o); wait > 0 {
		out.Problems = append(out.Problems, FittingProblem{Kind: ProblemInCombat, Blocking: true, Amount: wait.Seconds()})
	}
	next, problems := o.checkFitting(modules, stored)
	out.Problems = append(out.Problems, problems...)
	w.conclude(o, next, preview, &out)
	return out, true
}

// SwitchModule turns an installed module on or off, anywhere. ok is false if the object
// is gone. Safe for concurrent use.
func (w *World) SwitchModule(id uint64, slotKind string, slotIndex uint32, on bool) (out FittingOutcome, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	o, ok := w.objects[id]
	if !ok {
		return FittingOutcome{}, false
	}
	next, problems := o.switched(slotKind, slotIndex, on)
	out.Problems = problems
	w.conclude(o, next, false, &out)
	return out, true
}

// conclude fills in the outcome and, if nothing blocks it, turns o into next. That is one
// assignment under the lock, so nobody ever sees half a refit. Caller holds w.mu.
func (w *World) conclude(o, next *Object, preview bool, out *FittingOutcome) {
	if next == nil {
		return
	}
	blocked := slices.ContainsFunc(out.Problems, func(p FittingProblem) bool { return p.Blocking })
	if !preview && !blocked {
		*o = *next
		out.Applied = true
		if o.persistent {
			w.requestSave()
		}
	}
	info := next.info()
	out.Info = &info
}

// fittingAccess is whether o can be refitted here and now. Without a station that is the
// answer, whatever else is going on. Caller holds w.mu.
func (w *World) fittingAccess(o *Object) FittingAccess {
	switch {
	case !w.nearStation(o):
		return FittingAccess{Reason: ProblemNoStation}
	case w.combatWait(o) > 0:
		return FittingAccess{Reason: ProblemInCombat}
	}
	return FittingAccess{Allowed: true}
}

// nearStation reports whether o has a station in reach. It must be one that o knows of:
// otherwise the answer would give away a station that jams its sensors. Caller holds w.mu.
func (w *World) nearStation(o *Object) bool {
	for _, s := range w.objects {
		if _, structure := s.class(); structure && s != o &&
			distSq(o, s) <= refitRange*refitRange && o.stillSees(s, SensorContact) > SensorNone {
			return true
		}
	}
	return false
}

// combatWait is how long o has to wait until its last fight is over; 0 = it is.
//
// The player sees this value, so it must depend only on what the player is told anyway: a
// shot of their own, and a hit, which is reported even if the attacker is not seen. A shot
// that misses is not reported to its target, so it does not count for the target at all,
// seen or unseen. Neither does being aimed at.
//
// Caller holds w.mu.
func (w *World) combatWait(o *Object) time.Duration {
	if !o.fought {
		return 0
	}
	return max(o.lastFight+refitPeace-w.clock, 0)
}

// stationLends reports whether the station has these modules to give. For now it has
// everything, for free, and takes any module back (docs/modules.md "Fitting a ship"):
// buying, selling and private storage replace this function.
func stationLends(map[string]int64) bool { return true }

// slotSizes lists the size of each slot of a kind, by slot index.
func slotSizes(slots []catalog.Slot, kind string) []string {
	var out []string
	for _, s := range slots {
		if s.Kind == kind {
			for range s.Count {
				out = append(out, s.Size)
			}
		}
	}
	return out
}

// checkFitting works out o with a complete new fitting and set of spare modules. next is
// nil if there can be no such ship. Pure: o stays as it is.
func (o *Object) checkFitting(wanted []WantedModule, stored []StoredModule) (next *Object, problems []FittingProblem) {
	invalid := FittingProblem{Kind: ProblemInvalid, Blocking: true}
	if len(wanted) > maxFittedModules || len(stored) > maxStoredStacks {
		return nil, []FittingProblem{invalid}
	}

	sizes := map[string][]string{"internal": slotSizes(o.slots, "internal"), "external": slotSizes(o.slots, "external")}
	needed := map[string]int64{} // modules the new state consists of
	used := map[slotRef]bool{}
	var modules []Module
	for _, want := range wanted {
		p := FittingProblem{Blocking: true}
		free, known := sizes[want.SlotKind]
		if known { // anything else would only echo what the client made up
			p.SlotKind, p.SlotIndex = want.SlotKind, int(want.SlotIndex)
		}
		m, exists := catalog.ModuleByKey(want.Key)
		switch slot := (slotRef{want.SlotKind, int(want.SlotIndex)}); {
		case !exists || int64(want.SlotIndex) >= int64(len(free)) || used[slot]:
			p.Kind = ProblemInvalid
		case m.SlotKind != want.SlotKind:
			p.Kind = ProblemWrongSlot
		case !catalog.Fits(m.SizeClass, free[slot.index]):
			p.Kind = ProblemSlotTooSmall
		default:
			used[slot] = true
			needed[m.Key]++
			modules = append(modules, moduleOf(m, slot.index, want.Off))
			continue
		}
		problems = append(problems, p)
	}

	var cargo []Cargo
	for _, c := range o.cargo {
		if c.Category != categoryModule {
			cargo = append(cargo, c)
		}
	}
	items := len(cargo)
	for _, s := range stored {
		m, exists := catalog.ModuleByKey(s.Key)
		if !exists || s.Quantity < 0 || s.Quantity > maxStoredQuantity {
			problems = append(problems, invalid)
			continue
		}
		if s.Quantity == 0 {
			continue
		}
		needed[m.Key] += s.Quantity
		// The same module in two stacks is one stack.
		if i := slices.IndexFunc(cargo[items:], func(c Cargo) bool { return c.Item == m.Key }); i >= 0 {
			cargo[items+i].Quantity += s.Quantity
		} else {
			cargo = append(cargo, spareModule(m, s.Quantity))
		}
	}

	for _, m := range o.modules {
		needed[m.Key]--
	}
	for _, c := range o.cargo {
		if c.Category == categoryModule {
			needed[c.Item] -= c.Quantity
		}
	}
	for key, n := range needed {
		if n <= 0 {
			delete(needed, key)
		}
	}
	if len(problems) == 0 && !stationLends(needed) {
		problems = append(problems, invalid)
	}
	if len(problems) > 0 {
		return nil, problems
	}

	next = o.refitted(modules, cargo, false)
	if missing := missingPower(modules); missing > 0 {
		problems = append(problems, FittingProblem{Kind: ProblemPower, Blocking: true, Amount: missing})
	}
	// Old data can be overfull, and there is no way yet to throw cargo away. So a refit
	// may leave such a hold as full as it was, but not make it worse.
	excess := func(o *Object) int64 { return max(o.usedVolume()-o.capacity(), 0) }
	if over := excess(next); over > excess(o) {
		problems = append(problems, FittingProblem{Kind: ProblemHold, Blocking: true, Amount: float64(over)})
	}
	return next, append(problems, next.warnings()...)
}

// switched works out o with one module turned on or off. next is nil if the slot is
// empty. Pure: o stays as it is.
func (o *Object) switched(slotKind string, slotIndex uint32, on bool) (next *Object, problems []FittingProblem) {
	i := slices.IndexFunc(o.modules, func(m Module) bool {
		return m.SlotKind == slotKind && int64(m.SlotIndex) == int64(slotIndex)
	})
	if i < 0 {
		p := FittingProblem{Kind: ProblemInvalid, Blocking: true}
		if slotKind == "internal" || slotKind == "external" {
			p.SlotKind, p.SlotIndex = slotKind, int(slotIndex)
		}
		return nil, []FittingProblem{p}
	}
	if o.modules[i].Off == !on {
		same := *o
		return &same, same.warnings()
	}
	modules := slices.Clone(o.modules)
	modules[i].Off = !on
	next = o.refitted(modules, o.cargo, true)
	// This also covers switching off a generator the others need. A ship from an older
	// database may lack power already; it can be repaired step by step.
	if missing := missingPower(modules); missing > missingPower(o.modules) {
		problems = append(problems, FittingProblem{Kind: ProblemPower, Blocking: true, Amount: missing})
	}
	return next, append(problems, next.warnings()...)
}

// refitted returns o with other modules and cargo, and works out what becomes of its
// condition. Nothing gets better by it, except that new armour plates are new. switching
// is for changes in flight, where only switches were turned.
func (o *Object) refitted(modules []Module, cargo []Cargo, switching bool) *Object {
	next := *o
	next.modules = slices.Clone(modules)
	next.cargo = slices.Clone(cargo)
	slices.SortFunc(next.modules, bySlot)
	next.recompute()
	next.fittingChanged()
	next.cargoChanged() // cargo bays change the capacity, too

	next.health = carriedOver(o.health, o.maxHealth(), next.maxHealth())
	if switching {
		next.shield = min(o.shield, next.maxShield())
	} else {
		next.shield = carriedOver(o.shield, o.maxShield(), next.maxShield())
		if !slices.Equal(plateKeys(o.modules), plateKeys(next.modules)) {
			next.armour = plating(next.modules)
		}
	}
	next.energy = min(o.energy, next.attrs.energyCapacity)

	// A weapon that stays where it is keeps its cooldown. Any other one starts with a full
	// one, and so does one that is switched on: with power for one weapon only, two could
	// otherwise take turns.
	before := map[slotRef]Module{}
	for _, m := range o.modules {
		before[m.slot()] = m
	}
	next.cooldowns = nil
	for _, m := range next.modules {
		if m.Params.Damage <= 0 {
			continue
		}
		if was := before[m.slot()]; was.Key != m.Key || was.Off && !m.Off {
			next.startCooldown(m.slot(), m.Params.Cooldown)
		} else if left := o.cooldowns[m.slot()]; left > 0 {
			next.startCooldown(m.slot(), left)
		}
	}
	return &next
}

// carriedOver is what is left of a condition after its maximum changed: never more than
// before, and never a larger share of the maximum.
func carriedOver(value, before, now float64) float64 {
	if before <= 0 || now <= 0 {
		return 0
	}
	if now < before {
		value *= now / before
	}
	return min(value, now)
}

func bySlot(a, b Module) int {
	if a.SlotKind != b.SlotKind {
		if a.SlotKind == "internal" {
			return -1
		}
		return 1
	}
	return a.SlotIndex - b.SlotIndex
}

// plateKeys lists the armour plates, wherever they are.
func plateKeys(modules []Module) (keys []string) {
	for _, m := range modules {
		if m.Params.Armour > 0 {
			keys = append(keys, m.Key)
		}
	}
	slices.Sort(keys)
	return keys
}

// warnings lists what a player probably did not intend.
func (o *Object) warnings() (out []FittingProblem) {
	if o.attrs.thrust <= 0 {
		out = append(out, FittingProblem{Kind: ProblemNoThrust})
	}
	if o.attrs.scanner <= 0 {
		out = append(out, FittingProblem{Kind: ProblemNoSensor})
	}
	for _, wep := range o.attrs.weapons {
		if wep.ammoItem != "" && o.findAmmo(wep) == nil {
			out = append(out, FittingProblem{Kind: ProblemNoAmmo, SlotKind: wep.slot.kind, SlotIndex: wep.slot.index})
		}
	}
	return out
}
