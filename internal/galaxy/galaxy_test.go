package galaxy

import (
	"reflect"
	"testing"
)

func TestCommonKnowledgeHidesUnlisted(t *testing.T) {
	m := Map{
		Sectors: []Sector{
			{ID: 1, CommonKnowledge: true},
			{ID: 2, CommonKnowledge: true},
			{ID: 3}, // secret
		},
		Gates: []Gate{
			{ID: 1, SectorAID: 1, SectorBID: 2},
			{ID: 2, SectorAID: 2, SectorBID: 3}, // would reveal sector 3
			{ID: 3, SectorAID: 3, SectorBID: 1}, // the same, other end
		},
		Features: []Feature{
			{ID: 1, SectorID: 1, CommonKnowledge: true},
			{ID: 2, SectorID: 1},                        // secret
			{ID: 3, SectorID: 3, CommonKnowledge: true}, // listed, but in a secret sector
		},
	}
	want := Map{Sectors: m.Sectors[:2], Gates: m.Gates[:1], Features: m.Features[:1]}
	if got := m.CommonKnowledge(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CommonKnowledge:\n got %+v\nwant %+v", got, want)
	}
}

func TestSectorLookup(t *testing.T) {
	m := Map{Sectors: []Sector{{ID: 4, X: 40}, {ID: 7, X: 70}}}
	if s, ok := m.Sector(7); !ok || s.X != 70 {
		t.Fatalf("Sector(7) = %+v, %v", s, ok)
	}
	if _, ok := m.Sector(1); ok {
		t.Fatalf("Sector(1) should not exist")
	}
}
