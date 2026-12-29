package game

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// The balance of the catalogue: fights between all sensible fittings of a hull. The
// numbers in the catalogue are placeholders; what must hold whatever they are is that
// every kind of module is worth having and that no fitting beats all others.

// short names keep the reports readable.
var short = map[string]string{
	"gen_hydrogen_basic": "gen", "battery_common_n": "batt", "thruster_ion": "ion", "sprint_thruster_common_n": "sprint",
	"shield_basic": "shield", "fast_shield_common_n": "fast", "armour_plates_common_n": "armour",
	"turret_basic": "CANNON", "laser_common_n": "LASER", "missile_launcher_common_n": "MISSILE",
	"sensor_basic": "sensor", "jammer_basic": "jammer", "solar_panel_common_n": "solar",
}

type fitting struct {
	name    string
	modules []string
	ship    *Object
}

func (f fitting) has(key string) bool { return slices.Contains(f.modules, key) }

// multisets lists every choice of n keys, repeats allowed.
func multisets(keys []string, n int) (out [][]string) {
	if n == 0 {
		return [][]string{nil}
	}
	for i, k := range keys {
		for _, rest := range multisets(keys[i:], n-1) {
			out = append(out, append([]string{k}, rest...))
		}
	}
	return out
}

// warship fits a hull for a fight, with ammunition for all its weapons.
func warship(class string, modules []string) *Object {
	c, _ := catalog.ClassByKey(class)
	o := &Object{typeKey: class, baseMass: c.BaseMass, slots: c.Slots, cargoCapacity: c.BaseCargoVolume}
	next := map[string]int{}
	for _, key := range modules {
		m, ok := catalog.ModuleByKey(key)
		if !ok {
			panic("no module " + key)
		}
		o.modules = append(o.modules, moduleOf(m, next[m.SlotKind], false))
		next[m.SlotKind]++
		if m.Params.AmmoItem != "" && !slices.ContainsFunc(o.cargo, func(c Cargo) bool { return c.Item == m.Params.AmmoItem }) {
			it, _ := catalog.ItemByKey(m.Params.AmmoItem)
			o.cargo = append(o.cargo, cargoOf(it, 180/it.Volume))
		}
	}
	o.recompute()
	o.stampFull()
	return o
}

// sensible lists every fitting of a hull a player might fight with: it moves, is armed,
// has enough power, and carries nothing that is of no use to it.
func sensible(class string) (out []fitting) {
	inner := multisets([]string{"gen_hydrogen_basic", "battery_common_n", "thruster_ion", "sprint_thruster_common_n",
		"shield_basic", "fast_shield_common_n", "armour_plates_common_n"}, 4)
	outer := multisets([]string{"turret_basic", "laser_common_n", "missile_launcher_common_n", "sensor_basic", "jammer_basic", "solar_panel_common_n"}, 2)
	for _, in := range inner {
		for _, ex := range outer {
			f := fitting{modules: append(slices.Clone(in), ex...)}
			var names []string
			for _, k := range f.modules {
				names = append(names, short[k])
			}
			f.name = strings.Join(names, " ")
			f.ship = warship(class, f.modules)
			laser := f.has("laser_common_n")
			spare := f.ship.attrs.spare()
			generators := strings.Count(f.name, "gen")
			if laser && !f.has("battery_common_n") && spare < 40 {
				continue // could hardly ever shoot
			}
			if missingPower(f.ship.modules) > 0 || f.ship.attrs.thrust == 0 || len(f.ship.attrs.weapons) == 0 ||
				f.has("battery_common_n") && !laser ||
				!laser && (spare >= 100 && generators > 0 || spare >= 20 && f.has("solar_panel_common_n")) {
				continue
			}
			out = append(out, f)
		}
	}
	return out
}

func clone(o *Object) *Object {
	c := *o
	c.cargo = slices.Clone(o.cargo)
	c.cooldowns = nil
	return &c
}

// duel lets two ships fight with average luck, by the rules of the real combat. Each
// closes in until its weapons reach, and one with the longer reach keeps its distance.
// It returns who is left, 0 for neither, and after how many seconds.
func duel(first, second *Object) (winner int, seconds float64) {
	const dt, limit = 0.1, 240.0
	ships := [2]*Object{clone(first), clone(second)}
	var sight, want [2]float64
	for i, o := range ships {
		foe := ships[1-i]
		size, _ := foe.class()
		sight[i] = detectionRange(o.attrs.scanner, foe.attrs.jammer, size) * silhouetteShare
		for _, w := range o.attrs.weapons {
			want[i] = max(want[i], w.weaponRange)
		}
		want[i] = min(want[i], sight[i]) * 0.95
	}
	dist := 5000.0
	for t := 0.0; t < limit; t += dt {
		for i, o := range ships {
			o.rechargeShield(dt)
			o.fillEnergy(dt)
			o.coolWeapons(dt)
			if dist > want[i] {
				dist = max(dist-o.attrs.maxSpeed*dt, want[i])
			} else if want[i] > want[1-i] {
				dist = min(dist+o.attrs.maxSpeed*dt, want[i])
			}
		}
		for i, o := range ships {
			foe := ships[1-i]
			for _, w := range o.attrs.weapons {
				if dist <= w.weaponRange && dist <= sight[i] && o.cooldowns[w.slot] <= 0 && o.consumeShot(w) {
					o.startCooldown(w.slot, w.cooldown)
					applyDamage(foe, w.class, w.damage*hitChance(w, foe))
				}
			}
		}
		switch a, b := ships[0].health > 0, ships[1].health > 0; {
		case a && !b:
			return 1, t
		case b && !a:
			return 2, t
		case !a && !b:
			return 0, t
		}
	}
	return 0, limit
}

// tournament returns the winner of every pairing: +1 row, -1 column, 0 neither.
func tournament(all []fitting) [][]int {
	won := make([][]int, len(all))
	for i := range won {
		won[i] = make([]int, len(all))
	}
	var wg sync.WaitGroup
	for i := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range all {
				if winner, _ := duel(all[i].ship, all[j].ship); winner > 0 {
					won[i][j] = 3 - 2*winner
				}
			}
		}()
	}
	wg.Wait()
	return won
}

// TestNoFittingIsBest: everything can be beaten, and every kind of module belongs to a
// good fitting on at least one hull. Run it with -v for the table.
func TestNoFittingIsBest(t *testing.T) {
	classes := []string{"skiff", "corvette"}
	reports := make([]string, len(classes))
	best := make([]map[string]int, len(classes)) // by module: rank of the best fitting with it, in percent
	t.Run("hulls", func(t *testing.T) {
		for c, class := range classes {
			t.Run(class, func(t *testing.T) {
				t.Parallel()
				all := sensible(class)
				won := tournament(all)
				wins, losses, order := make([]int, len(all)), make([]int, len(all)), make([]int, len(all))
				for i := range all {
					order[i] = i
					for j := range all {
						switch won[i][j] {
						case 1:
							wins[i]++
						case -1:
							losses[i]++
						}
					}
					if losses[i] < 2 || wins[i]*100 > 92*len(all) {
						t.Errorf("%s: %q beats %d of %d and loses to %d", class, all[i].name, wins[i], len(all), losses[i])
					}
				}
				slices.SortStableFunc(order, func(a, b int) int { return wins[b] - wins[a] })
				report := fmt.Sprintf("%s: %d fittings\n", class, len(all))
				best[c] = map[string]int{}
				for rank, i := range order {
					if rank < 12 || rank%40 == 0 {
						report += fmt.Sprintf("%4d. %-40s wins %3d%% losses %3d%%\n", rank+1, all[i].name, 100*wins[i]/len(all), 100*losses[i]/len(all))
					}
					for _, key := range all[i].modules {
						if _, ok := best[c][key]; !ok {
							best[c][key] = 100 * rank / len(all)
						}
					}
				}
				reports[c] = report
			})
		}
	})
	t.Log("\n" + strings.Join(reports, "\n"))
	for key, name := range short {
		skiff, corvette := best[0][key], best[1][key]
		t.Logf("%-8s the best fitting with it is in the top %d%% (skiff), %d%% (corvette)", name, skiff+1, corvette+1)
		if min(skiff, corvette) > 33 {
			t.Errorf("%s is in no good fitting", name)
		}
	}
}

// better replaces every module of a fitting by the version of another tier.
func better(modules []string, tier catalog.Tier) (out []string) {
	for _, key := range modules {
		m, _ := catalog.ModuleByKey(key)
		for _, other := range catalog.Modules {
			if other.Family == m.Family && other.SizeClass == m.SizeClass && other.Tier == tier {
				out = append(out, other.Key)
			}
		}
	}
	return out
}

// TestCommonCanBeatRare: a rare fitting is much better than the same one in common, but
// what is right against it can still beat it with common modules.
func TestCommonCanBeatRare(t *testing.T) {
	all := sensible("skiff")
	beatable, duels, commonWins, twins := 0, 0, 0, 0
	for _, f := range all {
		rare := warship("skiff", better(f.modules, catalog.TierRare))
		if missingPower(rare.modules) > 0 {
			t.Errorf("%s lacks power in rare", f.name)
		}
		if winner, _ := duel(f.ship, rare); winner == 1 {
			twins++
		}
		lost := false
		for _, g := range all {
			duels++
			if winner, _ := duel(g.ship, rare); winner == 1 {
				commonWins++
				lost = true
			}
		}
		if lost {
			beatable++
		}
	}
	t.Logf("%d of %d rare fittings can be beaten by a common one; common wins %d%% of all duels against rare", beatable, len(all), 100*commonWins/duels)
	if twins > 0 {
		t.Errorf("%d fittings beat themselves in rare", twins)
	}
	if beatable < len(all)/2 || commonWins*100 > 40*duels {
		t.Errorf("rare is too good or not good enough")
	}
}

// equalDuels are ships a player would call normal: common modules, one weapon and a
// sensor.
var equalDuels = map[string][]string{
	"cannon, shield + armour":     {"gen_hydrogen_basic", "thruster_ion", "shield_basic", "armour_plates_common_n", "turret_basic", "sensor_basic"},
	"cannon, armour + armour":     {"gen_hydrogen_basic", "thruster_ion", "armour_plates_common_n", "armour_plates_common_n", "turret_basic", "sensor_basic"},
	"cannon, fast shield, sprint": {"gen_hydrogen_basic", "gen_hydrogen_basic", "sprint_thruster_common_n", "fast_shield_common_n", "turret_basic", "sensor_basic"},
	"laser, shield, battery":      {"gen_hydrogen_basic", "battery_common_n", "thruster_ion", "shield_basic", "laser_common_n", "sensor_basic"},
	"laser, shield, generator":    {"gen_hydrogen_basic", "gen_hydrogen_basic", "thruster_ion", "shield_basic", "laser_common_n", "sensor_basic"},
	"laser, armour, battery":      {"gen_hydrogen_basic", "battery_common_n", "thruster_ion", "armour_plates_common_n", "laser_common_n", "sensor_basic"},
	"laser, fast shield, sprint":  {"gen_hydrogen_basic", "gen_hydrogen_basic", "sprint_thruster_common_n", "fast_shield_common_n", "laser_common_n", "sensor_basic"},
	"missiles, shield":            {"gen_hydrogen_basic", "gen_hydrogen_basic", "thruster_ion", "shield_basic", "missile_launcher_common_n", "sensor_basic"},
	"missiles, armour + armour":   {"gen_hydrogen_basic", "thruster_ion", "armour_plates_common_n", "armour_plates_common_n", "missile_launcher_common_n", "sensor_basic"},
}

// fight runs a duel in a real world with real luck, at a distance where both can shoot,
// and returns who won and how long it took.
func fight(first, second *Object, seed uint64) (winner int, seconds float64) {
	w := New()
	w.SetRNG(rand.New(rand.NewPCG(seed, 3)).Float64)
	for i, o := range []*Object{clone(first), clone(second)} {
		o.ID, o.x = uint64(i+1), float64(i)*2000
		w.objects[o.ID] = o
	}
	w.SetFire(1, 2)
	w.SetFire(2, 1)
	for range 3000 {
		w.Tick(100 * time.Millisecond)
		if w.Count() < 2 {
			break
		}
	}
	if w.objects[2] == nil && w.objects[1] != nil {
		winner = 1
	} else if w.objects[1] == nil && w.objects[2] != nil {
		winner = 2
	}
	return winner, w.clock.Seconds()
}

// TestEqualShipsFightAboutAMinute runs the real combat between two of the same.
func TestEqualShipsFightAboutAMinute(t *testing.T) {
	const rounds = 60
	for name, modules := range equalDuels {
		for _, class := range []string{"skiff", "corvette"} {
			sum := 0.0
			ship := warship(class, modules)
			for seed := range uint64(rounds) {
				_, s := fight(ship, ship, seed)
				sum += s
			}
			average := sum / rounds
			t.Logf("%-28s %-9s %3.0f s", name, class, average)
			if average < 40 || average > 80 {
				t.Errorf("%s, %s: a fight takes %.0f s, want 40 to 80", name, class, average)
			}
		}
	}
}

// TestWeaponTriangleDecides: with the same luck, hull and engine, the weapon that is
// right against a defence breaks it faster than the wrong one.
func TestWeaponTriangleDecides(t *testing.T) {
	timeTo := func(weapon, defence string, class string) float64 {
		attacker := warship(class, []string{"gen_hydrogen_basic", "gen_hydrogen_basic", "battery_common_n", "thruster_ion", weapon, "sensor_basic"})
		target := warship(class, []string{"gen_hydrogen_basic", "thruster_ion", defence, defence, "sensor_basic"})
		if class == "corvette" {
			target.attrs.maxSpeed = 0
		}
		sum := 0.0
		for seed := range uint64(40) {
			w := New()
			w.SetRNG(rand.New(rand.NewPCG(seed, 5)).Float64)
			a, b := clone(attacker), clone(target)
			a.ID, b.ID, b.x = 1, 2, 2000
			a.cargo = []Cargo{{Item: "ammunition", Quantity: 1000}, {Item: "missiles", Quantity: 1000}}
			w.objects[1], w.objects[2] = a, b
			w.SetFire(1, 2)
			for w.Count() == 2 && w.clock < 10*time.Minute {
				w.Tick(100 * time.Millisecond)
			}
			sum += w.clock.Seconds()
		}
		return sum / 40
	}
	const cannon, laser, missile, shield, armour = "turret_basic", "laser_common_n", "missile_launcher_common_n", "shield_basic", "armour_plates_common_n"
	for _, class := range []string{"skiff", "corvette"} {
		times := map[string]float64{}
		for _, weapon := range []string{cannon, laser, missile} {
			for _, defence := range []string{shield, armour} {
				times[weapon+defence] = timeTo(weapon, defence, class)
				t.Logf("%-9s %-8s against two %-7s %3.0f s", class, short[weapon], short[defence], times[weapon+defence])
			}
		}
		if times[cannon+armour] >= times[laser+armour] || times[laser+shield] >= times[cannon+shield] {
			t.Errorf("%s: the weapon triangle does not decide: %v", class, times)
		}
	}
	if small, large := timeTo(missile, armour, "skiff"), timeTo(missile, armour, "corvette"); small < large*0.8 {
		t.Errorf("missiles are better against the small ship: %.0f s and %.0f s", small, large)
	}
}

// TestDuelTable prints who wins how often between the usual ships, for the report.
func TestDuelTable(t *testing.T) {
	names := []string{"cannon, shield + armour", "cannon, armour + armour", "cannon, fast shield, sprint", "laser, shield, generator", "laser, armour, battery", "laser, fast shield, sprint", "missiles, shield", "missiles, armour + armour"}
	const rounds = 40
	for _, class := range []string{"skiff", "corvette"} {
		table := fmt.Sprintf("%-28s", class+": row wins % / time")
		for i := range names {
			table += fmt.Sprintf("%10d", i+1)
		}
		for i, a := range names {
			table += fmt.Sprintf("\n%d %-26s", i+1, a)
			for _, b := range names {
				wins, sum := 0, 0.0
				for seed := range uint64(rounds) {
					winner, s := fight(warship(class, equalDuels[a]), warship(class, equalDuels[b]), seed)
					if winner == 1 {
						wins++
					}
					sum += s
				}
				table += fmt.Sprintf("%4d%%/%3.0fs", 100*wins/rounds, sum/rounds)
			}
		}
		t.Log("\n" + table)
	}
}
