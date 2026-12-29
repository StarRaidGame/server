package session

import (
	"google.golang.org/protobuf/proto"

	"github.com/xuedi/starraid-server/internal/galaxy"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// pbGalaxyMap builds the map a client is allowed to see. The filter sits here, in
// the only path from the geography to the wire, so no caller can forget it. Common
// knowledge only for now; what a character has learned is a later slice.
func pbGalaxyMap(all galaxy.Map) *pb.GalaxyMap {
	known := all.CommonKnowledge()
	out := &pb.GalaxyMap{Shape: &pb.GalaxyShape{
		Radius: galaxy.Radius, ArmCount: galaxy.ArmCount,
		Twist: galaxy.Twist, Rotation: galaxy.Rotation,
	}}
	for _, s := range known.Sectors {
		out.Sectors = append(out.Sectors, &pb.MapSector{
			Id: s.ID, Name: s.Name, Position: &pb.Vec2{X: s.X, Y: s.Y},
			Danger: s.Danger, FactionKey: s.FactionKey,
		})
	}
	for _, g := range known.Gates {
		out.Gates = append(out.Gates, &pb.MapGate{
			Id: g.ID, SectorAId: g.SectorAID, SectorBId: g.SectorBID,
			PositionA: &pb.Vec2{X: g.AX, Y: g.AY}, PositionB: &pb.Vec2{X: g.BX, Y: g.BY},
		})
	}
	for _, f := range known.Features {
		out.Features = append(out.Features, &pb.MapFeature{
			Id: f.ID, SectorId: f.SectorID, Kind: f.Kind, Name: f.Name,
			Position: &pb.Vec2{X: f.X, Y: f.Y}, Radius: f.Radius, Richness: f.Richness,
		})
	}
	return out
}

// GalaxyMapSize returns the encoded size in bytes of the GalaxyMap reply for the
// given geography, so startup can warn before a player finds out that the map no
// longer fits one frame (wire.MaxFrameSize).
func GalaxyMapSize(all galaxy.Map) int {
	return proto.Size(&pb.ServerMessage{Msg: &pb.ServerMessage_GalaxyMap{GalaxyMap: pbGalaxyMap(all)}})
}
