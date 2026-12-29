package session

import (
	"net"
	"testing"
	"time"

	"github.com/xuedi/starraid-server/internal/game"
	"github.com/xuedi/starraid-server/internal/wire"

	pb "github.com/xuedi/starraid-protocol/gen/go/starraid/v1"
)

// ownWorld is a World with one object whose readouts the test sets directly.
type ownWorld struct {
	World
	info              game.ObjectInfo
	hold              game.CargoHold
	infoRev, cargoRev uint64
}

func (w *ownWorld) InfoSince(_, rev uint64) (game.ObjectInfo, uint64, bool) {
	return w.info, w.infoRev, rev != w.infoRev
}

func (w *ownWorld) CargoSince(_, rev uint64) (game.CargoHold, uint64, bool) {
	return w.hold, w.cargoRev, rev != w.cargoRev
}

// TestOwnInfoSync pins when the own attributes and the hold are sent again: only
// for real changes, and SelfInfo never faster than selfInfoMinInterval.
func TestOwnInfoSync(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	received := make(chan *pb.ServerMessage, 16)
	go func() {
		defer close(received)
		for {
			m, err := wire.ReadServerMessage(client)
			if err != nil {
				return
			}
			received <- m
		}
	}()

	w := &ownWorld{infoRev: 1, cargoRev: 1}
	w.info.Mass = 1000
	var own ownInfo
	start := time.Now()
	// step syncs at the given time and checks what was sent. The pipe is unbuffered,
	// so a message is with the reader before sync returns.
	step := func(name string, at time.Duration, want ...string) {
		t.Helper()
		if err := own.sync(server, w, 1, start.Add(at)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, kind := range want {
			select {
			case m := <-received:
				if got := string(m.ProtoReflect().WhichOneof(m.ProtoReflect().Descriptor().Oneofs().Get(0)).Name()); got != kind {
					t.Fatalf("%s: want %s, got %s", name, kind, got)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: %s not sent", name, kind)
			}
		}
		select {
		case m := <-received:
			t.Fatalf("%s: unexpected message %v", name, m)
		case <-time.After(20 * time.Millisecond):
		}
	}

	step("first", 0, "self_info", "cargo_update")
	step("idle", 5*time.Second)

	w.infoRev++
	step("same values derived again", 6*time.Second)

	w.hold.UsedVolume, w.info.CargoUsedVolume = 7, 7
	w.info.Cargo = []game.CargoInfo{{Item: "ammunition", Quantity: 7}}
	w.infoRev++
	w.cargoRev++
	step("only cargo changed", 7*time.Second, "cargo_update")

	w.info.Mass = 1100
	w.infoRev++
	step("mass changed", 8*time.Second, "self_info")

	w.info.Mass = 1200
	w.infoRev++
	w.cargoRev++
	step("changed again too soon", 8*time.Second+100*time.Millisecond, "cargo_update")
	step("held back until the interval is over", 8*time.Second+selfInfoMinInterval, "self_info")
	if own.sent.Mass != 1200 {
		t.Fatalf("want the latest mass 1200, got %v", own.sent.Mass)
	}

	w.info.Modules = []game.ModuleInfo{{Key: "thruster_ion", Running: false}}
	w.infoRev++
	step("module changed", 20*time.Second, "self_info")
}
