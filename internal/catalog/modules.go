package catalog

import (
	"math"
	"strings"
)

// Tier is how good a module is within its kind (docs/modules.md). The values are those
// of the wire enum; the database holds the names.
type Tier uint8

const (
	TierNone Tier = iota
	TierCommon
	TierAdvanced
	TierRare
)

var tierNames = [...]string{"", "common", "advanced", "rare"}

func (t Tier) String() string {
	if int(t) < len(tierNames) {
		return tierNames[t]
	}
	return ""
}

// TierByName is the reverse of String, TierNone for an unknown name.
func TierByName(name string) Tier {
	for i, n := range tierNames {
		if n == name {
			return Tier(i)
		}
	}
	return TierNone
}

// Weapon classes: the rows of the weapon triangle (package game, damageShare).
const (
	Cannon  = "cannon"
	Laser   = "laser"
	Missile = "missile"
)

// ModuleParams is the behaviour-parameter schema shared by the catalog (which
// serialises it into module_types.params) and the server's attribute derivation
// (which parses it back — see package game). A module's ROLE is read from which
// fields are set: PowerOutput>0 → generator, ShieldCapacity>0 → shield,
// Thrust>0 → thruster, Scanner>0 or ScanReach>0 → sensor, Jammer>0 or Decoy>0 →
// jammer, Damage>0 → weapon.
type ModuleParams struct {
	PowerOutput       float64 `json:"power_output,omitempty"`
	FuelItem          string  `json:"fuel_item,omitempty"` // fuel burn is a later slice, carried but unused
	FuelBurnPerEnergy float64 `json:"fuel_burn_per_energy,omitempty"`
	EnergyCapacity    float64 `json:"energy_capacity,omitempty"` // added to the ship's energy store
	PowerDraw         float64 `json:"power_draw,omitempty"`
	ShieldCapacity    float64 `json:"shield_capacity,omitempty"`
	RechargeRate      float64 `json:"recharge_rate,omitempty"` // shield points per second
	Armour            float64 `json:"armour,omitempty"`
	Thrust            float64 `json:"thrust,omitempty"`
	Scanner           float64 `json:"scanner,omitempty"`      // sensor strength (interest management)
	ScanReach         float64 `json:"scan_reach,omitempty"`   // factor on the range of manual scans only
	Jammer            float64 `json:"jammer,omitempty"`       // jamming strength (interest management)
	Decoy             float64 `json:"decoy,omitempty"`        // weaker sensors get false scan details (docs/sensors.md)
	CargoVolume       int64   `json:"cargo_volume,omitempty"` // added to the hold

	// Weapon parameters (Damage>0 marks a weapon). Cooldown is seconds between shots;
	// Range is the max engagement distance (world units, inside perception so the sensor
	// gate decides visibility before range decides reach). A shot takes AmmoPerShot of
	// AmmoItem from the hold and EnergyPerShot from the energy store, whichever is set.
	WeaponClass   string  `json:"weapon_class,omitempty"`
	Damage        float64 `json:"damage,omitempty"`
	Range         float64 `json:"range,omitempty"`
	Cooldown      float64 `json:"cooldown,omitempty"`
	AmmoItem      string  `json:"ammo_item,omitempty"`
	AmmoPerShot   int64   `json:"ammo_per_shot,omitempty"`
	EnergyPerShot float64 `json:"energy_per_shot,omitempty"`
}

// Module is a code-defined installable module.
type Module struct {
	Key         string
	Name        string
	Group       string // power, engine, defence, weapon, sensor, cargo
	Family      string // the same for all tiers and sizes
	Description string
	Tier        Tier
	SlotKind    string // "internal" / "external"
	SizeClass   string // the smallest slot it fits
	Mass        int64
	Volume      int64 // as a spare module in the hold
	Params      ModuleParams
}

// family is one kind of module (docs/modules.md "The catalogue"): the numbers of its
// common version in its smallest size. All tiers and sizes are worked out from it.
type family struct {
	key, name, group string
	legacy           string // key of the version with these very numbers, if it is older than the scheme
	slot             string // "internal" / "external"
	sizes            string // size classes it exists in, the first one with these numbers
	onlyRare         bool   // exists as a rare module only, with these very numbers
	mass, volume     int64
	params           ModuleParams
	description      string
}

// families is the whole module catalogue. Every number is a PLACEHOLDER for the author
// to tune; TestNoFittingIsBest (package game) reports what a change does to fights.
var families = []family{
	{key: "hydrogen_generator", name: "Hydrogen Generator", group: "power", legacy: "gen_hydrogen_basic", slot: "internal", sizes: "NBH", mass: 200, volume: 40,
		params:      ModuleParams{PowerOutput: 100, FuelItem: "hydrogen", FuelBurnPerEnergy: 0.01},
		description: "The normal source of power."},
	{key: "nuclear_reactor", name: "Nuclear Reactor", group: "power", slot: "internal", sizes: "BH", mass: 1100, volume: 200,
		params:      ModuleParams{PowerOutput: 900},
		description: "Much more power for its mass, for large ships only."},
	{key: "solar_panel", name: "Solar Panel", group: "power", slot: "external", sizes: "N", mass: 60, volume: 25,
		params:      ModuleParams{PowerOutput: 30},
		description: "A little power without using an internal slot."},
	{key: "battery", name: "Battery", group: "power", slot: "internal", sizes: "NBH", mass: 120, volume: 30,
		params:      ModuleParams{EnergyCapacity: 3000},
		description: "Stores spare power for energy weapons."},

	{key: "ion_thruster", name: "Ion Thruster", group: "engine", legacy: "thruster_ion", slot: "internal", sizes: "NBH", mass: 100, volume: 30,
		params:      ModuleParams{Thrust: 250000, PowerDraw: 40},
		description: "Normal speed for modest power."},
	{key: "sprint_thruster", name: "Sprint Thruster", group: "engine", slot: "internal", sizes: "NBH", mass: 140, volume: 40,
		params:      ModuleParams{Thrust: 450000, PowerDraw: 75},
		description: "Fast, but very power-hungry."},

	{key: "shield_generator", name: "Shield Generator", group: "defence", legacy: "shield_basic", slot: "internal", sizes: "NBH", mass: 150, volume: 40,
		params:      ModuleParams{ShieldCapacity: 500, RechargeRate: 4, PowerDraw: 30},
		description: "A strong shield that recharges slowly."},
	{key: "fast_shield", name: "Fast Shield", group: "defence", slot: "internal", sizes: "NBH", mass: 150, volume: 40,
		params:      ModuleParams{ShieldCapacity: 320, RechargeRate: 9, PowerDraw: 30},
		description: "A weaker shield that recharges quickly."},
	{key: "armour_plates", name: "Armour Plates", group: "defence", slot: "internal", sizes: "NBH", mass: 600, volume: 60,
		params:      ModuleParams{Armour: 500},
		description: "Needs no power, but is heavy and is only renewed at a station."},

	{key: "cannon", name: "Cannon", group: "weapon", legacy: "turret_basic", slot: "external", sizes: "N", mass: 90, volume: 30,
		params:      ModuleParams{WeaponClass: Cannon, Damage: 60, Range: 2500, Cooldown: 1, AmmoItem: "ammunition", AmmoPerShot: 1, PowerDraw: 10},
		description: "Breaks armour, weak against shields. Uses ammunition."},
	{key: "laser", name: "Laser", group: "weapon", slot: "external", sizes: "N", mass: 80, volume: 30,
		params:      ModuleParams{WeaponClass: Laser, Damage: 52, Range: 2500, Cooldown: 1, EnergyPerShot: 75, PowerDraw: 10},
		description: "Breaks shields, weak against armour. Uses stored energy."},
	{key: "missile_launcher", name: "Missile Launcher", group: "weapon", slot: "external", sizes: "N", mass: 400, volume: 40,
		params:      ModuleParams{WeaponClass: Missile, Damage: 140, Range: 3500, Cooldown: 3, AmmoItem: "missiles", AmmoPerShot: 1, PowerDraw: 15},
		description: "Long range and slow. Often misses small, fast ships."},

	{key: "sensor", name: "Sensor Array", group: "sensor", legacy: "sensor_basic", slot: "external", sizes: "N", mass: 80, volume: 25,
		params:      ModuleParams{Scanner: 100, PowerDraw: 15},
		description: "Sees other ships from further away."},
	{key: "long_range_scanner", name: "Long-Range Scanner", group: "sensor", slot: "external", sizes: "N", mass: 100, volume: 30,
		params:      ModuleParams{ScanReach: 1.5, PowerDraw: 20},
		description: "Manual scans reach further; passive sight stays the same."},
	{key: "jammer", name: "Jammer", group: "sensor", legacy: "jammer_basic", slot: "external", sizes: "N", mass: 120, volume: 30,
		params:      ModuleParams{Jammer: 100, PowerDraw: 25},
		description: "Makes the ship harder to see."},
	// A decoy is only believed if other external modules can stand in for its power draw
	// (package game, decoy.go). 20 is also that of the common long-range scanner.
	{key: "decoy_jammer", name: "Decoy Jammer", group: "sensor", legacy: "jammer_decoy", slot: "external", sizes: "N", onlyRare: true, mass: 120, volume: 30,
		params:      ModuleParams{Decoy: 150, PowerDraw: 20},
		description: "Weaker sensors get false details from a scan."},

	{key: "cargo_bay", name: "Cargo Bay", group: "cargo", slot: "internal", sizes: "NBH", mass: 80, volume: 50,
		params:      ModuleParams{CargoVolume: 200},
		description: "More room in the hold."},
}

// tiers says what a tier does to the output of a module and to what it draws. Power
// draws are rounded to whole numbers.
var tiers = []struct {
	tier         Tier
	name         string // prefix of the display name
	output, draw float64
}{
	{TierCommon, "", 1, 1},
	{TierAdvanced, "Advanced ", 1.25, 1.15},
	{TierRare, "Rare ", 1.5, 1.3},
}

// sizeWork is how many normal modules one of a size class replaces: in output, power
// draw, mass, capacity and volume.
var sizeWork = map[byte]float64{'N': 1, 'B': 4, 'H': 12}

// Modules is the module roster: every family in all its tiers and sizes.
//
// Keys are family_tier_size, for example "shield_generator_advanced_b". The modules that
// existed before the scheme keep their keys, since ships in databases refer to them.
var Modules = buildModules()

var modulesByKey = func() map[string]Module {
	out := make(map[string]Module, len(Modules))
	for _, m := range Modules {
		out[m.Key] = m
	}
	return out
}()

func buildModules() []Module {
	var out []Module
	for _, f := range families {
		for i := range len(f.sizes) {
			size := sizeWork[f.sizes[i]] / sizeWork[f.sizes[0]]
			for _, t := range tiers {
				if f.onlyRare && t.tier != TierRare {
					continue
				}
				output, draw := t.output, t.draw
				if f.onlyRare {
					output, draw = 1, 1
				}
				m := Module{
					Key:  f.key + "_" + t.tier.String() + "_" + strings.ToLower(f.sizes[i:i+1]),
					Name: t.name + f.name, Group: f.group, Family: f.key, Description: f.description,
					Tier: t.tier, SlotKind: f.slot, SizeClass: f.sizes[i : i+1],
					Mass: int64(float64(f.mass) * size), Volume: int64(float64(f.volume) * size),
					Params: scaled(f.params, output*size, draw*size, output),
				}
				if len(f.sizes) > 1 && i > 0 || f.sizes[0] != 'N' {
					m.Name += " " + m.SizeClass // otherwise two modules in one list look the same
				}
				if f.legacy != "" && i == 0 && (t.tier == TierCommon || f.onlyRare) {
					m.Key = f.legacy
				}
				out = append(out, m)
			}
		}
	}
	return out
}

// scaled applies tier and size to the parameters of a family. reach is the factor on
// what a long-range scanner adds; ranges, cooldowns and the cost of a shot never change.
func scaled(p ModuleParams, output, draw, reach float64) ModuleParams {
	for _, v := range []*float64{&p.PowerOutput, &p.EnergyCapacity, &p.ShieldCapacity, &p.RechargeRate,
		&p.Armour, &p.Thrust, &p.Scanner, &p.Jammer, &p.Decoy, &p.Damage} {
		*v *= output
	}
	p.CargoVolume = int64(math.Round(float64(p.CargoVolume) * output))
	p.PowerDraw = math.Round(p.PowerDraw * draw)
	if p.ScanReach > 0 {
		p.ScanReach = 1 + (p.ScanReach-1)*reach
	}
	return p
}
