package game

import (
	"math"
	"sort"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// Object attribute readouts for the client's info/scan panel (see the plan
// .claude/plans/client-info-scan-panel.md, docs/objects.md). This surfaces state
// the server already derives (attributes.go) — no new gameplay rules. Two paths:
//
//   * InfoSince and CargoSince return the COMPLETE attribute set and hold of an
//     object the caller owns (the session pushes them as SelfInfo and CargoUpdate,
//     at login and whenever they change).
//   * Scan(observer, target) returns a PARTIAL set gated by a coarse reveal level
//     (scanLevel in sensors.go), and false if the target runs a decoy jammer that
//     beats the observer's sensor (decoy.go).

// WeaponInfo is one fitted turret's derived, wire-ready spec.
type WeaponInfo struct {
	Name     string
	Damage   float64
	Range    float64
	Cooldown float64
	AmmoItem string

	Class         string
	EnergyPerShot float64
}

// CargoInfo is one cargo stack, wire-ready.
type CargoInfo struct {
	Item       string
	Name       string
	Quantity   int64
	UnitMass   int64
	UnitVolume int64
	Category   string
	Tier       catalog.Tier // of a spare module
}

// CargoHold is the content of an object's hold. UsedVolume may exceed
// CapacityVolume: the capacity is enforced when something is added, but old data can be
// overfull.
type CargoHold struct {
	Cargo          []CargoInfo
	UsedVolume     int64
	CapacityVolume int64
}

// ModuleEffect is one thing a module does (the keys are listed in info.proto).
type ModuleEffect struct {
	Key   string
	Value float64
}

// ModuleInfo is one installed module, wire-ready. Effects are what the module does
// when it runs, so they are listed even while Running is false.
type ModuleInfo struct {
	Key       string
	Name      string
	SlotKind  string
	SlotIndex int
	SizeClass string
	Mass      int64
	Running   bool
	Effects   []ModuleEffect
	Tier      catalog.Tier
	Enabled   bool // the owner's switch, and only told to the owner
}

// SlotInfo is a group of equal slots the hull offers, fitted or not.
type SlotInfo struct {
	Kind      string
	SizeClass string
	Count     int
}

// ObjectInfo is the wire-ready attribute readout of an object: its identity, the
// derived caps, and the installed fitting. A gated (scan) readout leaves the
// fields the reveal level withholds at their zero value ("unknown" on screen); a
// new field stays withheld from scans below FULL until gateInfo lists it.
type ObjectInfo struct {
	Name            string
	TypeKey         string
	Mass            float64
	MaxSpeed        float64
	PowerProduction float64
	PowerDraw       float64
	ShieldCapacity  float64
	ShieldRecharge  float64
	Scanner         float64
	Jammer          float64
	Weapons         []WeaponInfo
	Cargo           []CargoInfo
	Modules         []ModuleInfo // internal slots first, then by slot index
	Slots           []SlotInfo

	CargoUsedVolume     int64
	CargoCapacityVolume int64

	SensorRange float64 // where the ship detects a normal-sized one without a jammer

	Armour         float64 // of the running plates, undamaged
	EnergyCapacity float64
}

// info builds the COMPLETE attribute readout from the object's identity + derived
// attrs + fitting. Caller holds w.mu.
func (o *Object) info() ObjectInfo {
	info := ObjectInfo{
		Name:            o.name,
		TypeKey:         o.typeKey,
		Mass:            float64(o.attrs.totalMass),
		MaxSpeed:        o.attrs.maxSpeed,
		PowerProduction: o.attrs.powerProduction,
		PowerDraw:       o.attrs.powerDraw,
		ShieldCapacity:  o.attrs.shieldCapacity,
		ShieldRecharge:  o.attrs.shieldRecharge,
		Scanner:         o.attrs.scanner,
		Jammer:          o.attrs.jammer,
		SensorRange:     detectionRange(o.attrs.scanner, 0, "N"),
		Armour:          o.attrs.armour,
		EnergyCapacity:  o.attrs.energyCapacity,
	}
	for _, wep := range o.attrs.weapons {
		info.Weapons = append(info.Weapons, WeaponInfo{
			Name: wep.name, Damage: wep.damage, Range: wep.weaponRange, Cooldown: wep.cooldown, AmmoItem: wep.ammoItem,
			Class: wep.class, EnergyPerShot: wep.energyPerShot,
		})
	}
	for i, m := range o.modules {
		info.Modules = append(info.Modules, ModuleInfo{
			Key: m.Key, Name: m.Name, SlotKind: m.SlotKind, SlotIndex: m.SlotIndex,
			SizeClass: m.SizeClass, Mass: m.Mass,
			Running: o.attrs.moduleRunning[i], Effects: ModuleEffects(m.Params),
			Tier: m.Tier, Enabled: !m.Off,
		})
	}
	sort.SliceStable(info.Modules, func(i, j int) bool {
		a, b := info.Modules[i], info.Modules[j]
		if a.SlotKind != b.SlotKind {
			return a.SlotKind == "internal"
		}
		return a.SlotIndex < b.SlotIndex
	})
	for _, s := range o.slots {
		info.Slots = append(info.Slots, SlotInfo{Kind: s.Kind, SizeClass: s.Size, Count: s.Count})
	}
	hold := o.hold()
	info.Cargo = hold.Cargo
	info.CargoUsedVolume = hold.UsedVolume
	info.CargoCapacityVolume = hold.CapacityVolume
	return info
}

// hold builds the readout of the object's cargo. A used-up stack stays in o.cargo
// with quantity 0, but it is nothing the hold contains. Caller holds w.mu.
func (o *Object) hold() CargoHold {
	h := CargoHold{CapacityVolume: o.capacity(), UsedVolume: o.usedVolume()}
	for _, c := range o.cargo {
		if c.Quantity <= 0 {
			continue
		}
		h.Cargo = append(h.Cargo, CargoInfo{
			Item: c.Item, Name: c.Name, Quantity: c.Quantity, UnitMass: c.UnitMass, UnitVolume: c.UnitVolume,
			Category: c.Category, Tier: c.Tier,
		})
	}
	return h
}

// ModuleEffects lists the non-zero parameters of a module that mean something to a
// player, under the keys documented in info.proto.
func ModuleEffects(p catalog.ModuleParams) []ModuleEffect {
	var out []ModuleEffect
	for _, e := range []ModuleEffect{
		{"power_output", p.PowerOutput},
		{"power_draw", p.PowerDraw},
		{"shield_capacity", p.ShieldCapacity},
		{"shield_recharge", p.RechargeRate},
		{"thrust", p.Thrust},
		{"scanner", p.Scanner},
		{"jammer", p.Jammer},
		{"decoy", p.Decoy},
		{"damage", p.Damage},
		{"range", p.Range},
		{"cooldown", p.Cooldown},
		{"energy_per_shot", p.EnergyPerShot},
		{"armour", p.Armour},
		{"energy_capacity", p.EnergyCapacity},
		{"cargo_volume", float64(p.CargoVolume)},
		{"scan_reach", p.ScanReach},
	} {
		if e.Value != 0 {
			out = append(out, e)
		}
	}
	return out
}

// InfoSince returns the complete attribute readout of an object if it was
// re-derived after revision rev, plus the revision to pass next time. Start with 0,
// which always answers. ok is false when there is nothing new or the object is gone.
// Content and revision are read under one lock, so no change is missed or reported
// twice. Used cargo does not count as a change here (see CargoSince), and a new
// revision can carry equal values. For the object's owner only: nothing is withheld.
func (w *World) InfoSince(id, rev uint64) (info ObjectInfo, next uint64, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	obj, exists := w.objects[id]
	if !exists || rev == obj.infoRev+1 { // +1 keeps 0 free for "seen nothing yet"
		return ObjectInfo{}, rev, false
	}
	return obj.info(), obj.infoRev + 1, true
}

// CargoSince is InfoSince for the content of the object's hold.
func (w *World) CargoSince(id, rev uint64) (hold CargoHold, next uint64, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	obj, exists := w.objects[id]
	if !exists || rev == obj.cargoRev+1 {
		return CargoHold{}, rev, false
	}
	return obj.hold(), obj.cargoRev + 1, true
}

// ScanLevel is the coarse reveal tier a scan is granted (mirrors the wire
// ScanLevel enum). Higher reveals strictly more.
type ScanLevel uint8

const (
	ScanFailed     ScanLevel = iota // out of range or gone — nothing revealed
	ScanSilhouette                  // presence + rough size (mass/class) only
	ScanBasic                       // + name and condition caps (speed/power/shield/sensors)
	ScanFull                        // + the full fitting (weapons + cargo)
)

// ScanReport is the result of a Scan: the granted reveal level, an ObjectInfo with
// only the fields that level permits, and the exact condition from ScanBasic on.
// Nothing in it says whether the details are true; only the server's own code knows.
type ScanReport struct {
	Level ScanLevel
	Info  ObjectInfo
	Stats CombatStats
}

// BeginScan tells the target that observer scans it, if the target notices. Safe for
// concurrent use.
func (w *World) BeginScan(observerID, targetID uint64, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	observer, target := w.objects[observerID], w.objects[targetID]
	if observer == nil || target == nil || observer == target {
		return
	}
	if !scanNoticed(math.Sqrt(distSq(observer, target)), target.sees(observer)) {
		return
	}
	for id, at := range target.scanWarned {
		if now.Sub(at) >= scanWarningInterval {
			delete(target.scanWarned, id)
		}
	}
	if _, recently := target.scanWarned[observerID]; recently {
		return
	}
	if target.scanWarned == nil {
		target.scanWarned = map[uint64]time.Time{}
	}
	target.scanWarned[observerID] = now
	w.logEvent(EventScanned, target, observer)
}

// Scan is the outcome of observer's scan of target at this moment: ScanFailed if
// either is gone or the target is out of range, else what the distance allows. A self
// scan returns the complete readout (you own it). Safe for concurrent use.
func (w *World) Scan(observerID, targetID uint64) ScanReport {
	w.mu.Lock()
	defer w.mu.Unlock()
	observer, target := w.objects[observerID], w.objects[targetID]
	if observer == nil || target == nil {
		return ScanReport{}
	}
	if target == observer {
		return ScanReport{Level: ScanFull, Info: target.info(), Stats: target.combatStats()}
	}
	report := ScanReport{Level: observer.scans(target)}
	if report.Level < ScanBasic {
		report.Info = gateInfo(target.info(), report.Level)
		return report // nothing in it that a decoy lies about
	}
	shown := target
	if target.fools(observer) {
		shown = target.falseSelf(w.decoyRNG)
		target.lastLie = lie{name: shown.name, details: detailsKey(shown.cargo, shown.modules)}
	}
	report.Info = gateInfo(shown.info(), report.Level)
	for i := range report.Info.Modules {
		report.Info.Modules[i].Enabled = false // from outside only Running shows
	}
	report.Stats = target.combatStats()
	return report
}

// gateInfo returns the subset of a complete ObjectInfo permitted by level. The
// tiers are cumulative: FULL is everything, BASIC withholds the fitting (weapons,
// modules, slots, cargo), SILHOUETTE keeps only size/class, FAILED reveals nothing.
// Each tier lists what it reveals rather than what it hides, so a forgotten field is
// missing from a scan instead of leaking. Pure — the gating is unit-tested
// independently of distance/perception.
func gateInfo(full ObjectInfo, level ScanLevel) ObjectInfo {
	switch level {
	case ScanFull:
		return full
	case ScanBasic:
		return ObjectInfo{
			Name: full.Name, TypeKey: full.TypeKey, Mass: full.Mass, MaxSpeed: full.MaxSpeed,
			PowerProduction: full.PowerProduction, PowerDraw: full.PowerDraw,
			ShieldCapacity: full.ShieldCapacity, ShieldRecharge: full.ShieldRecharge,
			Scanner: full.Scanner, Jammer: full.Jammer,
		}
	case ScanSilhouette:
		return ObjectInfo{TypeKey: full.TypeKey, Mass: full.Mass}
	default:
		return ObjectInfo{}
	}
}
