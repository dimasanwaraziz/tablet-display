package server

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
)

// slowGNOME takes 5 ms per call, like a busy compositor.
type slowGNOME struct {
	mu  sync.Mutex
	evs []string
}

func (g *slowGNOME) rec(s string) error {
	time.Sleep(5 * time.Millisecond)
	g.mu.Lock()
	g.evs = append(g.evs, s)
	g.mu.Unlock()
	return nil
}
func (g *slowGNOME) GStreamerSource() string                   { return "" }
func (g *slowGNOME) Size() (int, int)                          { return 101, 101 }
func (g *slowGNOME) Input() display.Input                      { return g }
func (g *slowGNOME) Done() <-chan struct{}                     { return nil }
func (g *slowGNOME) Close() error                              { return nil }
func (g *slowGNOME) PointerMove(x, y float64) error            { return g.rec(fmt.Sprintf("move %.0f", x)) }
func (g *slowGNOME) PointerButton(display.Button, bool) error  { return g.rec("button") }
func (g *slowGNOME) Scroll(dx, dy int) error                   { return g.rec("scroll") }
func (g *slowGNOME) TouchDown(slot uint32, x, y float64) error { return g.rec("down") }
func (g *slowGNOME) TouchMove(slot uint32, x, y float64) error { return g.rec(fmt.Sprintf("tm %.0f", x)) }
func (g *slowGNOME) TouchUp(slot uint32) error                 { return g.rec("up") }

// A drag that arrives faster than GNOME takes it must not queue up: the
// data channel is never held, moves GNOME hasn't taken yet are replaced
// by the newest one, and down/up keep their order.
func TestSlowGNOMEDoesNotQueueMoves(t *testing.T) {
	g := &slowGNOME{}
	s := &Server{cfg: Config{Session: g}, touch: newSlotAllocator()}
	v := &viewer{touches: map[int]uint32{}}

	start := time.Now()
	s.handleInput(v, []byte(`{"t":"td","id":1,"x":0,"y":0}`))
	for i := 1; i <= 100; i++ {
		s.handleInput(v, fmt.Appendf(nil, `{"t":"tm","id":1,"x":%g,"y":0}`, float64(i)/100))
	}
	s.handleInput(v, []byte(`{"t":"tu","id":1}`))
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("handleInput held the channel for %v", d)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		g.mu.Lock()
		evs := append([]string(nil), g.evs...)
		g.mu.Unlock()
		if n := len(evs); n > 0 && evs[n-1] == "up" {
			if evs[0] != "down" || evs[n-2] != "tm 100" || n > 6 {
				t.Fatalf("GNOME got %v; want down, a few moves ending at tm 100, up", evs)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GNOME got %v, never the touch up", evs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
