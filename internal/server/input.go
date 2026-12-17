package server

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
)

// inputMsg is what the web page sends over the "input" data channel.
// Coordinates are normalized to 0..1 of the video picture.
//
//	{"t":"pm","x":0.5,"y":0.5}          pointer move (mouse / pen)
//	{"t":"pd","b":0,"x":..,"y":..}      pointer button down (0 left, 1 middle, 2 right)
//	{"t":"pu","b":0,"x":..,"y":..}      pointer button up
//	{"t":"w","dx":0,"dy":1}             wheel, discrete steps
//	{"t":"td","id":7,"x":..,"y":..}     touch down (id = browser pointerId)
//	{"t":"tm","id":7,"x":..,"y":..}     touch move
//	{"t":"tu","id":7}                   touch up / cancel
//	{"t":"ping","c":123.4}              answered at once with {"t":"pong","c":123.4}
//	{"t":"ping","c":123.4,"f":1}        same, answered on the fast channel
//	{"t":"log","m":"..."}               the tablet's statistics, written to the terminal
type inputMsg struct {
	T  string  `json:"t"`
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	B  int     `json:"b"`
	ID int     `json:"id"`
	DX int     `json:"dx"`
	DY int     `json:"dy"`
	C  float64 `json:"c"`
	F  int     `json:"f"`
	M  string  `json:"m"`
}

func clamp01(f float64) float64 {
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

func (s *Server) handleInput(v *viewer, data []byte) {
	var m inputMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	switch m.T {
	case "ping":
		v.send(map[string]any{"t": "pong", "c": m.C, "f": m.F}, m.F == 1)
		return
	case "log":
		v.logStats(m.M)
		return
	}
	s.queueInput(v, m)
}

// maxInputQueue guards against a page that sends far more clicks than a
// person can. Moves never grow the queue: they replace each other.
const maxInputQueue = 256

// queueInput hands m to GNOME without holding up the data channel. Each
// call into GNOME waits for its answer; done right here, a busy GNOME
// would stall the channel and every touch would pile up behind it, to be
// replayed seconds late. Instead a move that GNOME hasn't taken yet is
// replaced by the newer one, and everything else keeps its order.
func (s *Server) queueInput(v *viewer, m inputMsg) {
	v.mu.Lock()
	n := len(v.inq)
	switch {
	case v.gone:
	case n > 0 && (m.T == "pm" || m.T == "tm") && v.inq[n-1].T == m.T && v.inq[n-1].ID == m.ID:
		v.inq[n-1] = m
	case n < maxInputQueue:
		v.inq = append(v.inq, m)
	}
	start := !v.injecting && len(v.inq) > 0
	v.injecting = v.injecting || start
	v.mu.Unlock()
	if start {
		go s.drainInput(v)
	}
}

func (s *Server) drainInput(v *viewer) {
	for {
		v.mu.Lock()
		if len(v.inq) == 0 || v.gone {
			v.inq, v.injecting = nil, false
			v.mu.Unlock()
			return
		}
		m := v.inq[0]
		v.inq = v.inq[1:]
		v.mu.Unlock()
		s.inject(v, m)
	}
}

// inject sends one input event to GNOME.
func (s *Server) inject(v *viewer, m inputMsg) {
	in := s.cfg.Session.Input()
	if in == nil {
		return
	}
	w, h := s.cfg.Session.Size()
	// Keep the last pixel inside the monitor; x == width would be off-screen.
	x := clamp01(m.X) * float64(w-1)
	y := clamp01(m.Y) * float64(h-1)

	var err error
	start := time.Now()
	defer func() { v.noteInput(time.Since(start)) }()
	switch m.T {
	case "pm":
		err = in.PointerMove(x, y)
	case "pd", "pu":
		if err = in.PointerMove(x, y); err == nil {
			err = in.PointerButton(button(m.B), m.T == "pd")
		}
	case "w":
		err = in.Scroll(m.DX, m.DY)
	case "td":
		v.mu.Lock()
		if _, dup := v.touches[m.ID]; dup || v.gone {
			v.mu.Unlock()
			return
		}
		slot, ok := s.touch.alloc()
		if ok {
			v.touches[m.ID] = slot
		}
		v.mu.Unlock()
		if ok {
			err = in.TouchDown(slot, x, y)
		}
	case "tm":
		v.mu.Lock()
		slot, ok := v.touches[m.ID]
		v.mu.Unlock()
		if ok {
			err = in.TouchMove(slot, x, y)
		}
	case "tu":
		v.mu.Lock()
		slot, ok := v.touches[m.ID]
		delete(v.touches, m.ID)
		v.mu.Unlock()
		if ok {
			err = in.TouchUp(slot)
			s.touch.release(slot)
		}
	}
	if err != nil {
		log.Printf("input %s dari %s gagal: %v", m.T, v.remote, err)
	}
}

// noteInput counts how long injecting one input event into GNOME took.
func (v *viewer) noteInput(d time.Duration) {
	v.mu.Lock()
	v.in.n++
	v.in.sum += d
	v.in.max = max(v.in.max, d)
	v.mu.Unlock()
}

// logStats writes what the tablet measured, next to what this side saw
// since the last report: so a slow tablet, a slow Wi-Fi and a slow GNOME
// can be told apart from the terminal.
func (v *viewer) logStats(msg string) {
	v.mu.Lock()
	in := v.in
	v.in = inputTiming{}
	dc := v.dc
	v.mu.Unlock()
	var out uint64
	if dc != nil {
		out = dc.BufferedAmount()
	}
	if len(msg) > 800 {
		msg = msg[:800]
	}
	avg := time.Duration(0)
	if in.n > 0 {
		avg = in.sum / time.Duration(in.n)
	}
	log.Printf("statistik %s: %q | PC: %d input, ke GNOME rata-rata %.1f ms maks %.1f ms, antrean ke tablet %d B",
		v.remote, msg, in.n, ms(avg), ms(in.max), out)
}

type inputTiming struct {
	n        int
	sum, max time.Duration
}

func button(b int) display.Button {
	switch b {
	case 1:
		return display.ButtonMiddle
	case 2:
		return display.ButtonRight
	}
	return display.ButtonLeft
}

// slotAllocator hands out touch slots shared by all viewers, so two tablets
// touching at once never reuse the same slot.
type slotAllocator struct {
	mu   sync.Mutex
	used map[uint32]bool
}

const maxTouchSlots = 10

func newSlotAllocator() *slotAllocator { return &slotAllocator{used: map[uint32]bool{}} }

func (a *slotAllocator) alloc() (uint32, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := uint32(0); i < maxTouchSlots; i++ {
		if !a.used[i] {
			a.used[i] = true
			return i, true
		}
	}
	return 0, false
}

func (a *slotAllocator) release(slot uint32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.used, slot)
}
