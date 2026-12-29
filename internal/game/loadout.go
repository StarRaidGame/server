package game

import (
	randv2 "math/rand/v2"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// loadout is a ready-made ship for connections that have none in the database.
type loadout struct {
	class   string
	modules []string
	// Cargo by item: a quantity between from and to, in tens.
	cargo map[string][2]int64
}

// devLoadouts are what dev/offline spawns and the dispatcher's bots fly. They are ships a
// player could have fitted, with ordinary modules, varied and with different amounts of
// cargo, so that a scan does not tell a bot from a player. Every one can move, see and
// fight. The first is the plain one.
var devLoadouts = []loadout{
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion", "armour_plates_common_n", "turret_basic", "sensor_basic"},
		cargo: map[string][2]int64{"ammunition": {120, 200}, "hydrogen": {20, 80}}},
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "fast_shield_common_n", "thruster_ion", "cargo_bay_common_n", "turret_basic", "sensor_basic"},
		cargo: map[string][2]int64{"ammunition": {120, 200}, "hydrogen": {20, 100}, "iron_ore": {10, 60}}},
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "shield_basic", "thruster_ion", "battery_common_n", "laser_common_n", "sensor_basic"},
		cargo: map[string][2]int64{"hydrogen": {50, 150}}},
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "gen_hydrogen_basic", "shield_basic", "thruster_ion", "laser_common_n", "sensor_basic"},
		cargo: map[string][2]int64{"hydrogen": {50, 150}, "ice": {10, 30}}},
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "gen_hydrogen_basic", "shield_basic", "thruster_ion", "missile_launcher_common_n", "sensor_basic"},
		cargo: map[string][2]int64{"missiles": {15, 30}, "hydrogen": {20, 80}}},
	{class: "skiff", modules: []string{"gen_hydrogen_basic", "armour_plates_common_n", "armour_plates_common_n", "thruster_ion", "sensor_advanced_n", "turret_basic"},
		cargo: map[string][2]int64{"ammunition": {120, 200}, "hydrogen": {20, 80}}},
}

// newDevObject builds a fresh dev/offline-spawn object from a loadout, with full
// condition. Used when a connection has no DB-loaded ship (dev/offline auth, dispatcher
// bots) so those objects are mobile, armed, and destroyable rather than inert.
func newDevObject(id uint64, l loadout) *Object {
	// It needs a name: a scan that finds none would tell a bot from a player.
	c, _ := catalog.ClassByKey(l.class)
	obj := &Object{ID: id, typeKey: l.class, name: shipNames[randv2.IntN(len(shipNames))],
		baseMass: c.BaseMass, slots: c.Slots, cargoCapacity: c.BaseCargoVolume}
	nextSlot := map[string]int{} // next free slot index per slot kind
	for _, k := range l.modules {
		if m, ok := catalog.ModuleByKey(k); ok {
			obj.modules = append(obj.modules, moduleOf(m, nextSlot[m.SlotKind], false))
			nextSlot[m.SlotKind]++
		}
	}
	for _, it := range catalog.Items {
		if n, ok := l.cargo[it.Key]; ok {
			obj.cargo = append(obj.cargo, cargoOf(it, n[0]+10*randv2.Int64N((n[1]-n[0])/10+1)))
		}
	}
	obj.recompute()
	obj.stampFull()
	return obj
}

// SetSpawnLoadout makes every dev/offline spawn use the same loadout instead of a random
// one. For tests. Safe for concurrent use.
func (w *World) SetSpawnLoadout(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.spawnLoadout = &devLoadouts[n]
}
