package server

import (
	"encoding/json"
	"log"
	"sync"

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
type inputMsg struct {
	T  string  `json:"t"`
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	B  int     `json:"b"`
	ID int     `json:"id"`
	DX int     `json:"dx"`
	DY int     `json:"dy"`
	C  float64 `json:"c"`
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
	if m.T == "ping" {
		v.sendJSON(map[string]any{"t": "pong", "c": m.C})
		return
	}
	in := s.cfg.Session.Input()
	if in == nil {
		return
	}
	w, h := s.cfg.Session.Size()
	// Keep the last pixel inside the monitor; x == width would be off-screen.
	x := clamp01(m.X) * float64(w-1)
	y := clamp01(m.Y) * float64(h-1)

	var err error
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
		if _, dup := v.touches[m.ID]; dup {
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
