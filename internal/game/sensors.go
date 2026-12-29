package game

import (
	"math"
	"time"

	"github.com/xuedi/starraid-server/internal/catalog"
)

// The sensor model: what a ship knows about another one (docs/sensors.md). Pure
// functions over distance and strengths; World applies them (see Observe, Scan). A
// new factor belongs in detectionRange, so passive sensors, scans, weapons and
// warnings all follow it.

// Every number of the model. All of them are PLACEHOLDERS for the author to tune.
const (
	// baseSensorRange is where a basic sensor (strength 100) detects a normal-sized
	// ship without a jammer.
	baseSensorRange = 10000.0

	// The observer's sensor: without one a ship still sees a little, and stacking them
	// ends at the maximum.
	sensorFactorBlind    = 0.4
	sensorFactorPerPoint = 0.6 / 100
	sensorFactorMax      = 2.0

	// The target's jammer: 1/(1 + jammer/(scanner+jammerResistance)).
	jammerResistance = 50.0

	// Passive levels, as shares of the detection range. A level once reached is only
	// lost levelMargin further out, so a contact at the limit does not flicker.
	silhouetteShare = 0.70
	identifiedShare = 0.40
	levelMargin     = 0.05

	// Scan levels, as shares of the detection range. The rest of it is a silhouette.
	scanFullShare  = 0.35
	scanBasicShare = 0.65

	// ScanDuration is how long a manual scan takes.
	ScanDuration = 1500 * time.Millisecond
	// scanNoticeRange is within which a scan is always noticed.
	scanNoticeRange = 2000.0
	// scanWarningInterval is the shortest time between two warnings about the same
	// scanning ship.
	scanWarningInterval = 5 * time.Second

	// Rough positions, see roughPosition.
	roughCell  = 1000.0
	roughDrift = 600.0

	// Upper limits of the condition bands, as shares of the maximum.
	bandCritical = 0.25
	bandDamaged  = 0.60
	bandGood     = 0.95
)

// sizeFactors is how much easier a bigger target is to detect.
var sizeFactors = map[string]float64{"S": 0.8, "N": 1, "B": 1.2, "H": 1.4, "M": 2}

// roughUncertainty is how far a rough position can be off: the reference point lies
// within half a cell diagonal of the cell's centre, and the object within roughDrift
// of the reference point. It is the same for every contact, because a value that
// depended on the target would describe it.
var roughUncertainty = int64(math.Ceil(roughCell/math.Sqrt2 + roughDrift + 1)) // +1: rounding to whole units

// SensorLevel is how much the passive sensors make out of a contact (mirrors the
// wire enum). Higher knows strictly more.
type SensorLevel uint8

const (
	SensorNone SensorLevel = iota
	SensorContact
	SensorSilhouette
	SensorIdentified
)

// ConditionBand is a rough condition (mirrors the wire enum).
type ConditionBand uint8

const (
	BandUnknown ConditionBand = iota
	BandNone
	BandCritical
	BandDamaged
	BandGood
	BandFull
)

// sensorFactor is how far a sensor of the given strength reaches, relative to a
// basic one.
func sensorFactor(scanner float64) float64 {
	return min(sensorFactorBlind+sensorFactorPerPoint*scanner, sensorFactorMax)
}

// detectionRange is the distance at which an observer detects a target.
func detectionRange(scanner, jammer float64, targetSize string) float64 {
	size, ok := sizeFactors[targetSize]
	if !ok {
		size = 1
	}
	return baseSensorRange * sensorFactor(scanner) * size / (1 + jammer/(scanner+jammerResistance))
}

// passiveLevel is what passive sensors show at a distance. Structures announce
// themselves, so they are identified as soon as they are detected.
func passiveLevel(dist, detection float64, structure bool) SensorLevel {
	switch {
	case dist > detection:
		return SensorNone
	case structure || dist <= detection*identifiedShare:
		return SensorIdentified
	case dist <= detection*silhouetteShare:
		return SensorSilhouette
	default:
		return SensorContact
	}
}

// keptLevel is passiveLevel for an observer that already had the target at level
// held: that level is only lost once the distance is levelMargin beyond its limit.
func keptLevel(held SensorLevel, dist, detection float64, structure bool) SensorLevel {
	level := passiveLevel(dist, detection, structure)
	if held > level {
		level = max(level, min(held, passiveLevel(dist, detection*(1+levelMargin), structure)))
	}
	return level
}

// scanLevel is what a manual scan reveals at a distance.
func scanLevel(dist, detection float64) ScanLevel {
	switch {
	case dist > detection:
		return ScanFailed
	case dist <= detection*scanFullShare:
		return ScanFull
	case dist <= detection*scanBasicShare:
		return ScanBasic
	default:
		return ScanSilhouette
	}
}

// scanNoticed reports whether a target notices being scanned. scanner is what its
// own passive sensors make out of the scanning ship.
func scanNoticed(dist float64, scanner SensorLevel) bool {
	return dist <= scanNoticeRange || scanner >= SensorSilhouette
}

// conditionBand is the rough condition for a value and its maximum. A ship without a
// shield reads the same as one whose shield is down.
func conditionBand(value, maximum float64) ConditionBand {
	if maximum <= 0 || value <= 0 {
		return BandNone
	}
	switch share := value / maximum; {
	case share < bandCritical:
		return BandCritical
	case share < bandDamaged:
		return BandDamaged
	case share < bandGood:
		return BandGood
	default:
		return BandFull
	}
}

// roughPosition is what is told about the position of a mere contact: the centre of
// the grid cell that holds the object's reference point. The reference point follows
// the object only in steps of more than roughDrift (see trackRough).
//
// Nobody can work out more than that:
//   - Averaging gives nothing, because the value has no noise.
//   - It belongs to the object and is the same for everybody. A grid of its own for
//     each contact or connection would invite logging in again, or comparing notes with
//     others, and intersecting the cells. Such a grid would also mark a contact that
//     was lost and came back under a new number.
//   - A change does not mean "just crossed a cell border", which would give one exact
//     coordinate. It only means "roughDrift away from an unknown point".
func roughPosition(refX, refY float64) (x, y int64) {
	centre := func(v float64) int64 { return round((math.Floor(v/roughCell) + 0.5) * roughCell) }
	return centre(refX), centre(refY)
}

// trackRough moves the reference point to the object once it is more than roughDrift
// away. Runs every tick after movement. Caller holds w.mu.
func (o *Object) trackRough() {
	if !o.roughSet || math.Hypot(o.x-o.roughX, o.y-o.roughY) > roughDrift {
		o.roughX, o.roughY, o.roughSet = o.x, o.y, true
	}
}

// class returns the size class and whether the object is a structure.
func (o *Object) class() (size string, structure bool) {
	c, _ := catalog.ClassByKey(o.typeKey)
	return c.SizeClass, c.Kind == "structure"
}

// detects returns the distance from o to target and the range at which o detects it.
func (o *Object) detects(target *Object) (dist, detection float64, structure bool) {
	size, structure := target.class()
	return math.Sqrt(distSq(o, target)), detectionRange(o.attrs.scanner, target.attrs.jammer, size), structure
}

// sees is what o's passive sensors make out of target, regardless of what was known
// before.
func (o *Object) sees(target *Object) SensorLevel {
	return passiveLevel(o.detects(target))
}

// stillSees is sees for an observer that already had the target at level held.
func (o *Object) stillSees(target *Object, held SensorLevel) SensorLevel {
	dist, detection, structure := o.detects(target)
	return keptLevel(held, dist, detection, structure)
}

// scans is what a manual scan of target by o reveals. A long-range scanner extends only
// this. Passive sight and what others notice of the scan do not change with it, and only
// something that is a contact can be scanned at all.
func (o *Object) scans(target *Object) ScanLevel {
	dist, detection, _ := o.detects(target)
	return scanLevel(dist, detection*o.attrs.scanReach)
}

// Contact is what an observer knows about another object: everything here may be sent
// to its client, except ID, which the session replaces by a contact number. What the
// level does not allow is empty. Comparable, so "did anything visible change?" is one
// comparison.
type Contact struct {
	ID          uint64
	Level       SensorLevel
	X, Y        int64
	Uncertainty int64 // 0 = exact
	SizeClass   string
	TypeKey     string
	Hull        ConditionBand
	Shield      ConditionBand
	Stats       CombatStats // only if HasStats: the contact the last scan locked on
	HasStats    bool
}

// contact fills in what an observer knows about o at the given level. Each level adds
// to the one below, so a new field stays hidden until it is added here.
func (o *Object) contact(level SensorLevel, exactStats bool) Contact {
	c := Contact{ID: o.ID, Level: level}
	if level == SensorContact {
		o.trackRough() // an object that has not seen a tick yet has no reference point
		c.X, c.Y = roughPosition(o.roughX, o.roughY)
		c.Uncertainty = roughUncertainty
	}
	if level >= SensorSilhouette {
		c.X, c.Y = round(o.x), round(o.y)
		c.SizeClass, _ = o.class()
	}
	if level >= SensorIdentified {
		c.TypeKey = o.typeKey
		c.Hull = conditionBand(o.health, o.maxHealth())
		c.Shield = conditionBand(o.shield, o.maxShield())
	}
	if exactStats {
		c.Stats, c.HasStats = o.combatStats(), true
	}
	return c
}

// Observation is everything a connection may tell its client about one moment.
type Observation struct {
	Self     ObjectState
	Alive    bool      // false: the own object is gone, only Events is filled
	Contacts []Contact // in no meaningful order
	Access   FittingAccess
	Events   []Event // since the cursor passed in
	Cursor   uint64  // to pass next time
}

// Observe returns what the object with the given id currently knows about its
// surroundings. held is the level of each contact the connection already has (for the
// margin), and tracked is the object the last scan locked on (0 = none). Contacts and
// events are read under one lock, so a destruction is always reported no later than
// the contact's disappearance. Safe for concurrent use.
func (w *World) Observe(id uint64, held map[uint64]SensorLevel, tracked, cursor uint64) Observation {
	w.mu.Lock()
	defer w.mu.Unlock()
	obs := Observation{}
	obs.Events, obs.Cursor = w.eventsFor(id, cursor)
	self, ok := w.objects[id]
	if !ok {
		return obs
	}
	obs.Self, obs.Alive = self.snapshot(), true
	obs.Access = w.fittingAccess(self)
	for oid, obj := range w.objects {
		if oid == id {
			continue
		}
		if level := self.stillSees(obj, held[oid]); level > SensorNone {
			obs.Contacts = append(obs.Contacts, obj.contact(level, oid == tracked && self.scans(obj) >= ScanBasic))
		}
	}
	return obs
}
