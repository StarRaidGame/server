package game

import (
	"math"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// unpowered is a catalog module that needs no power, so that a test ship does not need a
// generator for what the test is not about.
func unpowered(t *testing.T, key string) Module {
	t.Helper()
	m, ok := catalog.ModuleByKey(key)
	if !ok {
		t.Fatalf("catalog missing %s", key)
	}
	m.Params.PowerDraw = 0
	return Module{Mass: m.Mass, Params: m.Params}
}

// turretModule returns an unpowered cannon.
func turretModule(t *testing.T) Module {
	t.Helper()
	return unpowered(t, "turret_basic")
}

// armed builds a combat object at (x,y): base mass 1000 + one turret + ammo.
func armed(id uint64, x, y float64, ammo int64, turret Module) *Object {
	o := &Object{ID: id, x: x, y: y, baseMass: 1000,
		modules: []Module{turret},
		cargo:   []Cargo{{Item: "ammunition", UnitMass: 2, Quantity: ammo}},
	}
	o.recompute()
	o.stampFull()
	return o
}

// dummy builds an unfitted, unarmed target at (x,y) with base mass 1000.
func dummy(id uint64, x, y float64) *Object {
	o := &Object{ID: id, x: x, y: y, baseMass: 1000}
	o.recompute()
	o.stampFull()
	return o
}

// plated is a target with all three layers.
func plated(shield, armour, hull float64) *Object {
	return &Object{shield: shield, armour: armour, health: hull, attrs: attrs{armour: armour, shieldCapacity: shield}}
}

// TestApplyDamageLayers: a hit goes through shield, armour and hull, and what is left over
// from one layer counts in the next by that layer's own share.
func TestApplyDamageLayers(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		class                        string
		damage                       float64
		shield, armour, hull         float64
		leftShield, leftArm, leftHul float64
	}{
		{"cannon in the shield", catalog.Cannon, 40, 100, 100, 100, 70, 100, 100},
		{"laser in the shield", catalog.Laser, 40, 100, 100, 100, 40, 100, 100},
		{"missile in the shield", catalog.Missile, 40, 100, 100, 100, 60, 100, 100},
		{"cannon in the armour", catalog.Cannon, 40, 0, 100, 100, 0, 40, 100},
		{"laser in the armour", catalog.Laser, 40, 0, 100, 100, 0, 76, 100},
		{"missile in the hull", catalog.Missile, 40, 0, 0, 100, 0, 0, 50},
		// 30 shield take 40 of 100 damage, 60 armour 40 more, and 20 reach the hull.
		{"cannon through all", catalog.Cannon, 100, 30, 60, 100, 0, 0, 80},
		// 30 shield take 20 of 100, 30 armour 50, and 30 reach the hull.
		{"laser through all", catalog.Laser, 100, 30, 30, 100, 0, 0, 70},
		// 30 shield take 30 of 100, 30 armour 30, and 40 * 1.25 reach the hull.
		{"missile through all", catalog.Missile, 100, 30, 30, 100, 0, 0, 50},
		{"exactly the shield", catalog.Laser, 20, 30, 30, 100, 0, 30, 100},
		{"no class", "", 100, 30, 30, 100, 0, 0, 60},
		{"lethal", catalog.Cannon, 500, 0, 0, 100, 0, 0, -400},
		{"nothing", catalog.Cannon, 0, 10, 10, 10, 10, 10, 10},
	} {
		o := plated(tc.shield, tc.armour, tc.hull)
		applyDamage(o, tc.class, tc.damage)
		if d := math.Abs(o.shield-tc.leftShield) + math.Abs(o.armour-tc.leftArm) + math.Abs(o.health-tc.leftHul); d > 1e-9 {
			t.Errorf("%s: want %v/%v/%v, got %v/%v/%v", tc.name, tc.leftShield, tc.leftArm, tc.leftHul, o.shield, o.armour, o.health)
		}
	}
}

// TestHitChance pins what the chance depends on, and that the roll is the injected one.
func TestHitChance(t *testing.T) {
	cannon, missile := weaponSpec{class: catalog.Cannon}, weaponSpec{class: catalog.Missile}
	if !resolveHit(cannon, dummy(2, 0, 0), func() float64 { return 0 }) || resolveHit(cannon, dummy(2, 0, 0), func() float64 { return 0.999 }) {
		t.Errorf("the roll does not decide")
	}
	light, heavy := fit(1000, nil, nil), fit(200000, nil, nil)
	if hitChance(cannon, light) >= hitChance(cannon, heavy) || hitChance(cannon, light) != hitChance(weaponSpec{class: catalog.Laser}, light) {
		t.Errorf("cannon: light %v, heavy %v", hitChance(cannon, light), hitChance(cannon, heavy))
	}
	target := func(class string, thrusters ...string) *Object {
		return warship(class, append(thrusters, "gen_hydrogen_basic"))
	}
	previous := 0.0
	for _, o := range []*Object{
		target("skiff", "sprint_thruster_common_n"), target("skiff", "thruster_ion"), target("skiff"),
		target("corvette"), target("hauler"), target("cruiser"), target("station"),
	} {
		c := hitChance(missile, o)
		if c <= previous || c > 1 {
			t.Errorf("missile at %s with speed %.0f: chance %v after %v", o.typeKey, o.attrs.maxSpeed, c, previous)
		}
		previous = c
	}
}

// TestLaserUsesEnergy: a laser fires while the store lasts, then only as often as spare
// power fills it, and the store never goes above its capacity or below zero.
func TestLaserUsesEnergy(t *testing.T) {
	w := New()
	w.rng = func() float64 { return 0.999 } // miss, so the target lives
	laser := warship("skiff", []string{"gen_hydrogen_basic", "thruster_ion", "laser_common_n", "sensor_basic"})
	laser.ID = 1
	w.objects[1], w.objects[2] = laser, dummy(2, 100, 0)
	perShot := laser.attrs.weapons[0].energyPerShot
	if laser.energy != builtinEnergy || laser.attrs.spare() != 35 {
		t.Fatalf("starts with %v energy and %v spare power", laser.energy, laser.attrs.spare())
	}
	w.SetFire(1, 2)
	shots := 0
	for range 600 { // a minute
		before := laser.energy
		w.Tick(100 * time.Millisecond)
		if laser.energy < before {
			shots++
		}
		if laser.energy < 0 || laser.energy > builtinEnergy {
			t.Fatalf("energy %v", laser.energy)
		}
	}
	if want := int((builtinEnergy + 60*35) / perShot); shots < want-1 || shots > want+1 {
		t.Errorf("%d shots in a minute, want %d", shots, want)
	}
	w.CeaseFire(1)
	w.Tick(time.Minute)
	if laser.energy != builtinEnergy {
		t.Errorf("not refilled: %v", laser.energy)
	}
	if o := warship("skiff", []string{"gen_hydrogen_basic", "battery_common_n"}); o.energy != builtinEnergy+3000 {
		t.Errorf("battery: store of %v", o.energy)
	}
	// Without spare power nothing fills it.
	laser.attrs.powerDraw = laser.attrs.powerProduction
	laser.energy = 0
	if w.Tick(time.Minute); laser.energy != 0 {
		t.Errorf("filled without spare power: %v", laser.energy)
	}
}

// TestShotCostsNothingIfItFails: a weapon that needs both ammunition and energy takes
// neither if one is short.
func TestShotCostsNothingIfItFails(t *testing.T) {
	wep := weaponSpec{ammoItem: "ammunition", ammoPerShot: 1, energyPerShot: 10}
	o := &Object{energy: 5, cargo: []Cargo{{Item: "ammunition", Quantity: 3}}}
	if o.consumeShot(wep) || o.cargo[0].Quantity != 3 {
		t.Errorf("no energy: %+v", o.cargo)
	}
	o.energy, o.cargo[0].Quantity = 50, 0
	if o.consumeShot(wep) || o.energy != 50 {
		t.Errorf("no ammunition: energy %v", o.energy)
	}
}

// TestFireDamagesAndDestroys drives the full tick loop: a firing attacker whittles
// a target down and destroys it, emitting an EventDestroyed crediting the killer.
func TestFireDamagesAndDestroys(t *testing.T) {
	turret := turretModule(t)
	w := New()
	w.rng = func() float64 { return 0 } // always hit
	w.objects[1] = armed(1, 0, 0, 1000, turret)
	w.objects[2] = dummy(2, 100, 0) // in range (100 < 2500)
	cursor := w.EventSeq()

	w.SetFire(1, 2)
	for i := 0; i < 2000 && w.Count() == 2; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if _, ok := w.Get(2); ok {
		t.Fatalf("target should be destroyed after sustained fire")
	}

	events := w.Observe(1, nil, 0, cursor).Events
	if len(events) == 0 {
		t.Fatalf("expected combat events, got none")
	}
	var destroyed *Event
	for i := range events {
		if events[i].Kind == EventDestroyed {
			destroyed = &events[i]
		}
	}
	if destroyed == nil || destroyed.TargetID != 2 || destroyed.SourceID != 1 {
		t.Fatalf("want EventDestroyed{target:2, source:1}, got %+v", destroyed)
	}
	// The killer disengaged when its target died.
	if w.objects[1].firing {
		t.Fatalf("killer should have ceased fire after the target died")
	}
}

// TestFireCooldownGates verifies a weapon fires at most once per cooldown window.
func TestFireCooldownGates(t *testing.T) {
	turret := turretModule(t)
	w := New()
	w.rng = func() float64 { return 0 }
	w.objects[1] = armed(1, 0, 0, 1000, turret)
	w.objects[2] = dummy(2, 100, 0)
	w.SetFire(1, 2)

	w.Tick(100 * time.Millisecond) // one shot fires (cooldown → 1s)
	afterShot := w.objects[2].health
	if afterShot >= w.objects[2].maxHealth() {
		t.Fatalf("first tick should have landed a shot")
	}
	w.Tick(100 * time.Millisecond) // still cooling down — no shot
	if w.objects[2].health != afterShot {
		t.Fatalf("weapon fired again inside its cooldown window")
	}
}

// TestFireGatesOnRangePerceptionAmmo verifies the three no-shot gates: out of
// weapon range, hidden by a jammer, and out of ammunition.
func TestFireGatesOnRangePerceptionAmmo(t *testing.T) {
	turret := turretModule(t)

	// Out of weapon range (5000 > 2500): no damage.
	w := New()
	w.rng = func() float64 { return 0 }
	w.objects[1] = armed(1, 0, 0, 1000, turret)
	w.objects[2] = dummy(2, 5000, 0)
	full := w.objects[2].health
	w.SetFire(1, 2)
	for i := 0; i < 30; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if w.objects[2].health != full {
		t.Fatalf("out-of-range target took damage: %v (was %v)", w.objects[2].health, full)
	}

	// Within weapon range, but a jammer leaves the sensorless attacker a mere contact:
	// detected at 4000/(1+100/50) = 1333, a silhouette only from 933.
	w = New()
	w.rng = func() float64 { return 0 }
	w.objects[1] = armed(1, 0, 0, 1000, turret)
	jammed := &Object{ID: 2, x: 1000, y: 0, baseMass: 1000,
		modules: []Module{{Mass: 120, Params: catalog.ModuleParams{Jammer: 100}}}}
	jammed.recompute()
	jammed.stampFull()
	w.objects[2] = jammed
	full = w.objects[2].health
	w.SetFire(1, 2)
	for i := 0; i < 30; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if w.objects[2].health != full {
		t.Fatalf("mere contact took damage")
	}
	if !w.objects[1].firing || w.objects[1].cargo[0].Quantity != 1000 {
		t.Fatalf("the attacker should hold its fire but keep the target")
	}

	// Lost: the attacker disengages for good, even if the target comes back.
	jammed.x = 1500
	w.Tick(100 * time.Millisecond)
	jammed.x = 100
	w.Tick(100 * time.Millisecond)
	if w.objects[1].firing || jammed.health != full {
		t.Fatalf("fire resumed on a target that was lost from view")
	}

	// Ammo gate: one round → exactly one damaging shot, then no-op forever.
	w = New()
	w.rng = func() float64 { return 0 }
	w.objects[1] = armed(1, 0, 0, 1, turret) // a single round
	w.objects[2] = dummy(2, 100, 0)
	w.SetFire(1, 2)
	w.Tick(100 * time.Millisecond) // spends the round, lands one shot
	afterOne := w.objects[2].health
	if w.objects[1].cargo[0].Quantity != 0 {
		t.Fatalf("ammo not consumed: %d left", w.objects[1].cargo[0].Quantity)
	}
	for i := 0; i < 30; i++ {
		w.Tick(100 * time.Millisecond)
	}
	if w.objects[2].health != afterOne {
		t.Fatalf("weapon fired without ammunition")
	}
}

// TestWeaponDerivation verifies the catalog defines the turret as a weapon and
// recompute surfaces it in attrs.weapons with the params carried through.
func TestWeaponDerivation(t *testing.T) {
	turret, ok := catalog.ModuleByKey("turret_basic")
	if !ok || turret.Params.Damage <= 0 {
		t.Fatalf("catalog turret_basic missing/not a weapon: %+v (ok=%v)", turret, ok)
	}

	o := fit(1000, []Module{turretModule(t)}, nil)
	if len(o.attrs.weapons) != 1 {
		t.Fatalf("want 1 derived weapon, got %d", len(o.attrs.weapons))
	}
	w := o.attrs.weapons[0]
	if w.damage != turret.Params.Damage || w.weaponRange != turret.Params.Range || w.cooldown != turret.Params.Cooldown {
		t.Fatalf("weapon params not carried through: %+v vs %+v", w, turret.Params)
	}
	if w.ammoItem != "ammunition" || w.ammoPerShot != 1 {
		t.Fatalf("weapon ammo: want ammunition×1, got %s×%d", w.ammoItem, w.ammoPerShot)
	}

	// A hull with no turret derives no weapons.
	if bare := fit(1000, shieldFitting(), nil); len(bare.attrs.weapons) != 0 {
		t.Fatalf("unarmed hull: want 0 weapons, got %d", len(bare.attrs.weapons))
	}
}

// TestDevSpawnIsArmedCombatant verifies a dev/offline spawn is a fully-fitted
// combatant: mobile, armed, ammo-carrying, and stamped to full hull/shield.
func TestDevSpawnIsArmedCombatant(t *testing.T) {
	w := New()
	st := w.SpawnFor()
	o := w.objects[st.ID]

	if o.typeKey != "skiff" {
		t.Fatalf("dev spawn type_key: want skiff, got %q", o.typeKey)
	}
	if o.attrs.maxSpeed <= 0 {
		t.Fatalf("dev spawn should be mobile, got maxSpeed %v", o.attrs.maxSpeed)
	}
	if len(o.attrs.weapons) == 0 {
		t.Fatalf("dev spawn should be armed")
	}
	if o.health != o.maxHealth() || o.shield != o.maxShield() || o.armour != o.attrs.armour || o.shield+o.armour <= 0 {
		t.Fatalf("dev spawn should have full hull, shield and armour, got %v/%v/%v", o.health, o.shield, o.armour)
	}
	if len(o.cargo) == 0 {
		t.Fatalf("dev spawn should carry ammunition to fire")
	}
}

// TestDeriveMaxHealth pins the placeholder hull-capacity rule: deterministic over
// its input, and monotone in mass (a bigger hull is tankier).
func TestDeriveMaxHealth(t *testing.T) {
	light := fit(1000, nil, nil)
	heavy := fit(50000, nil, nil)

	if deriveMaxHealth(light) != deriveMaxHealth(fit(1000, nil, nil)) {
		t.Fatalf("deriveMaxHealth is not deterministic over mass")
	}
	if !(deriveMaxHealth(light) < deriveMaxHealth(heavy)) {
		t.Fatalf("bigger hull should be tankier: light=%v heavy=%v",
			deriveMaxHealth(light), deriveMaxHealth(heavy))
	}
	if deriveMaxHealth(fit(0, nil, nil)) < healthBaseFloor {
		t.Fatalf("a bare hull should still have the base-floor health, got %v",
			deriveMaxHealth(fit(0, nil, nil)))
	}
}

// shieldFitting is a power-positive generator+shield used by the recharge tests:
// production 100 ≥ shield draw 30, recharge 20/s toward a 500 cap.
func shieldFitting() []Module {
	return []Module{
		{Mass: 200, Params: catalog.ModuleParams{PowerOutput: 100}},
		{Mass: 150, Params: catalog.ModuleParams{ShieldCapacity: 500, PowerDraw: 30, RechargeRate: 20}},
	}
}

func TestShieldRechargeChargesAndClamps(t *testing.T) {
	o := fit(1000, shieldFitting(), nil)
	if o.attrs.shieldRecharge != 20 {
		t.Fatalf("derived recharge: want 20, got %v", o.attrs.shieldRecharge)
	}
	o.shield = 0
	o.rechargeShield(1.0)
	if o.shield != 20 {
		t.Fatalf("after 1s recharge: want 20, got %v", o.shield)
	}
	// Clamp at capacity: 495 + 20 = 515 → clamps to 500.
	o.shield = 495
	o.rechargeShield(1.0)
	if o.shield != 500 {
		t.Fatalf("recharge past cap: want clamp to 500, got %v", o.shield)
	}
	// Already full: no change.
	o.rechargeShield(1.0)
	if o.shield != 500 {
		t.Fatalf("recharge at cap: want 500, got %v", o.shield)
	}
}

func TestShieldRechargeHaltsUnderOverdraw(t *testing.T) {
	// Generator (output 10) too weak for the shield's 30 draw → shield cut.
	mods := []Module{
		{Mass: 200, Params: catalog.ModuleParams{PowerOutput: 10}},
		{Mass: 150, Params: catalog.ModuleParams{ShieldCapacity: 500, PowerDraw: 30, RechargeRate: 20}},
	}
	o := fit(1000, mods, nil)
	if o.attrs.shieldActive {
		t.Fatalf("overdraw: shield should be cut (draw 30 > production 10)")
	}
	o.shield = 0
	o.rechargeShield(1.0)
	if o.shield != 0 {
		t.Fatalf("recharge under overdraw: want 0 (halted), got %v", o.shield)
	}
}

// TestLoadStampsHealthShield verifies Load stamps full hull/shield when the DB
// carries no combat state, and resumes the persisted values when it does.
func TestLoadStampsHealthShield(t *testing.T) {
	h, s := int64(42), int64(7)
	w := New()
	w.Load([]Seed{
		{ID: 1, BaseMass: 1000, Modules: shieldFitting()},                         // NULL → stamp full
		{ID: 2, BaseMass: 1000, Modules: shieldFitting(), Health: &h, Shield: &s}, // persisted → resume
	})

	o1 := w.objects[1]
	if o1.health != o1.maxHealth() || o1.shield != o1.maxShield() {
		t.Fatalf("object 1 (NULL): want full hull/shield (%v/%v), got %v/%v",
			o1.maxHealth(), o1.maxShield(), o1.health, o1.shield)
	}
	if o1.maxShield() != 500 {
		t.Fatalf("object 1 maxShield: want 500, got %v", o1.maxShield())
	}

	o2 := w.objects[2]
	if o2.health != 42 || o2.shield != 7 {
		t.Fatalf("object 2 (persisted): want health 42 shield 7, got %v/%v", o2.health, o2.shield)
	}
}
