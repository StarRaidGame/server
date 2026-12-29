// Package catalog is the server-code source of truth for the world's STRUCTURE:
// the object classes (hull + basic attributes + slot capacity), the installable
// modules, and the cargo item kinds, defined as Go values. A Sync pushes them
// into the catalog tables (object_class / module_types / item_types) so the admin
// (and any tool) can discover what hulls/modules/items exist without importing
// this package — the DB is the contract (see docs/database.md, docs/objects.md).
//
// The catalog carries STRUCTURE and PARAMETERS only; it prescribes no loadout
// (the fitting is authored per instance by the admin seed / player) and no
// behaviour (how a generator turns fuel into power lives in code, keyed by these
// string keys — see the derivation in package game).
package catalog

import "strings"

// Slot is one hull slot-capacity entry: Count slots of (Kind, Size). It says what
// FITS, never what is fitted.
type Slot struct {
	Kind  string `json:"kind"`  // "internal" / "external"
	Size  string `json:"size"`  // "S"/"N"/"B"/"H"/"M"
	Count int    `json:"count"` // how many such slots the hull has
}

// Class is a code-defined object class: hull structure only — basic attributes +
// slot capacity. No loadout, no cargo (those are per-instance configuration).
type Class struct {
	Key             string
	Name            string
	Kind            string // "ship" / "structure" / "object"
	SizeClass       string // single char S/N/B/H/M
	BaseMass        int64
	BaseCargoVolume int64
	Slots           []Slot
}

// Item is a code-defined cargo item kind.
type Item struct {
	Key      string
	Name     string
	Category string // "fuel" / "resource" / "ammunition" / ...
	Mass     int64  // per unit
	Volume   int64  // per unit
}

// Classes is the code-defined hull roster (slot capacity only — no loadout). The
// player begins in the skiff; NPCs/structures/asteroids fill the rest. Numbers
// are placeholders (author-tunable). See the plan + docs/objects.md.
var Classes = []Class{
	{Key: "skiff", Name: "Skiff", Kind: "ship", SizeClass: "S", BaseMass: 1000, BaseCargoVolume: 300,
		// Generator, shield and thruster leave one internal slot to choose for, and a
		// weapon and a sensor fill the external ones (placeholder, author-tunable).
		Slots: []Slot{{Kind: "internal", Size: "N", Count: 4}, {Kind: "external", Size: "N", Count: 2}}},
	{Key: "corvette", Name: "Corvette", Kind: "ship", SizeClass: "N", BaseMass: 4000, BaseCargoVolume: 200,
		Slots: []Slot{{Kind: "internal", Size: "N", Count: 4}, {Kind: "external", Size: "N", Count: 2}}},
	{Key: "hauler", Name: "Hauler", Kind: "ship", SizeClass: "B", BaseMass: 14000, BaseCargoVolume: 5000,
		Slots: []Slot{{Kind: "internal", Size: "B", Count: 4}, {Kind: "external", Size: "N", Count: 1}}},
	{Key: "cruiser", Name: "Cruiser", Kind: "ship", SizeClass: "H", BaseMass: 40000, BaseCargoVolume: 1000,
		Slots: []Slot{{Kind: "internal", Size: "H", Count: 6}, {Kind: "external", Size: "N", Count: 4}}},
	{Key: "station", Name: "Station", Kind: "structure", SizeClass: "M", BaseMass: 200000, BaseCargoVolume: 20000,
		Slots: []Slot{{Kind: "internal", Size: "M", Count: 10}, {Kind: "external", Size: "B", Count: 4}}},
	{Key: "asteroid", Name: "Asteroid", Kind: "object", SizeClass: "B", BaseMass: 50000, BaseCargoVolume: 8000,
		Slots: nil},
}

// Items is the code-defined cargo item roster.
var Items = []Item{
	{Key: "hydrogen", Name: "Hydrogen", Category: "fuel", Mass: 1, Volume: 1},
	{Key: "iron_ore", Name: "Iron Ore", Category: "resource", Mass: 5, Volume: 2},
	{Key: "ammunition", Name: "Ammunition", Category: "ammunition", Mass: 2, Volume: 1},
	{Key: "missiles", Name: "Missiles", Category: "ammunition", Mass: 20, Volume: 7},
	{Key: "ice", Name: "Ice", Category: "resource", Mass: 3, Volume: 3},
}

// ClassByKey returns the class with the given key (and ok=false if none matches).
func ClassByKey(key string) (Class, bool) {
	for _, c := range Classes {
		if c.Key == key {
			return c, true
		}
	}
	return Class{}, false
}

// ModuleByKey returns the module with the given key (and ok=false if none matches).
func ModuleByKey(key string) (Module, bool) {
	m, ok := modulesByKey[key]
	return m, ok
}

// Fits reports whether a module of the given size class goes into a slot of the given
// size: the slot has to be at least as large. An unknown size fits nowhere.
func Fits(module, slot string) bool {
	const order = "SNBHM"
	m, s := strings.Index(order, module), strings.Index(order, slot)
	return module != "" && m >= 0 && m <= s
}

// ItemByKey returns the item with the given key (and ok=false if none matches).
func ItemByKey(key string) (Item, bool) {
	for _, it := range Items {
		if it.Key == key {
			return it, true
		}
	}
	return Item{}, false
}
