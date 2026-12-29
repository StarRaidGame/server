// Package galaxy holds the static geography of the world: the spiral shape, and
// the sectors, jump gates and map features loaded from the database at boot (see
// docs/world.md, docs/discovery.md). It changes rarely, so it lives apart from the
// ticking game.World and is read-only once loaded.
package galaxy

// The shape of the spiral. The arms are scenery for the map; sectors and gates are
// data. protocol/proto/starraid/v1/map.proto defines the formula these feed.
//
// The arm count and twist are PLACEHOLDERS (author decision): one arm per
// territorial faction, each turning about 230 degrees from the centre to the rim,
// which gives a rim pitch angle of about 14 degrees, like a real spiral galaxy.
//
// The admin seed places its sectors on these arms but cannot import this package,
// so it repeats the values (admin/cmd/seed/galaxy.go). Change both together.
const (
	Radius   int64   = 5_000_000_000 // units from the centre (0, 0) to the rim
	ArmCount uint32  = 5
	Twist    float64 = 4.0 // radians an arm turns from centre to rim
	Rotation float64 = 0.0 // angle of arm 0 at the centre
)

// Sector is a node of the galaxy; X, Y is its centre.
type Sector struct {
	ID              uint64
	Name            string
	X, Y            int64
	Danger          uint32 // 0 (safe) to 10
	FactionKey      string // "" = none
	CommonKnowledge bool
}

// Gate is a jump gate linking two sectors, with one end in each.
type Gate struct {
	ID             uint64
	SectorAID      uint64
	SectorBID      uint64
	AX, AY, BX, BY int64
}

// Feature is a place worth knowing within a sector.
type Feature struct {
	ID              uint64
	SectorID        uint64
	Kind            string
	Name            string
	X, Y            int64
	Radius          int64  // 0 = a single point
	Richness        uint32 // 0 = not applicable, 1 (poor) to 10 (rich)
	CommonKnowledge bool
}

// Map is a set of geography: everything there is when loaded from the database, or
// the part somebody knows (see CommonKnowledge). Treat it as immutable; sessions
// share it without locking.
type Map struct {
	Sectors  []Sector
	Gates    []Gate
	Features []Feature
}

// Sector returns the sector with the given id, and whether it exists.
func (m Map) Sector(id uint64) (Sector, bool) {
	for _, s := range m.Sectors {
		if s.ID == id {
			return s, true
		}
	}
	return Sector{}, false
}

// CommonKnowledge returns the part of the map every character knows from the start.
// Anything sent to a client must be assumed visible to the player, so this is the
// gate that keeps secrets on the server: a gate needs both its sectors to be known
// (it would give away the other one), a feature needs its own flag and its sector's.
func (m Map) CommonKnowledge() Map {
	var out Map
	known := make(map[uint64]bool, len(m.Sectors))
	for _, s := range m.Sectors {
		if s.CommonKnowledge {
			known[s.ID] = true
			out.Sectors = append(out.Sectors, s)
		}
	}
	for _, g := range m.Gates {
		if known[g.SectorAID] && known[g.SectorBID] {
			out.Gates = append(out.Gates, g)
		}
	}
	for _, f := range m.Features {
		if f.CommonKnowledge && known[f.SectorID] {
			out.Features = append(out.Features, f)
		}
	}
	return out
}
