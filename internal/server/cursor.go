package server

import (
	"sync"

	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
)

// cursorState is the PC's pointer as last reported by the encoder. The page
// draws it on top of the video, so it moves without waiting for a frame,
// like Chrome Remote Desktop does.
type cursorState struct {
	mu  sync.Mutex
	set bool
	cur encoder.CursorUpdate // PNG always holds the current shape
	seq uint64               // lets the page drop positions that come late
}

// SetCursor sends the pointer's position (and its shape, when it changed)
// to every viewer.
func (s *Server) SetCursor(c encoder.CursorUpdate) {
	s.cursor.mu.Lock()
	if c.PNG == "" {
		c.PNG = s.cursor.cur.PNG
	}
	shapeChanged := c.PNG != s.cursor.cur.PNG || !s.cursor.set
	s.cursor.cur, s.cursor.set = c, true
	s.cursor.seq++
	seq := s.cursor.seq
	s.cursor.mu.Unlock()

	msg := s.cursorMessage(c, shapeChanged)
	msg["s"] = seq
	s.mu.Lock()
	vs := make([]*viewer, 0, len(s.viewers))
	for v := range s.viewers {
		vs = append(vs, v)
	}
	s.mu.Unlock()
	for _, v := range vs {
		if shapeChanged {
			v.sendJSON(msg) // the picture must arrive
		} else {
			v.sendFastJSON(msg)
		}
	}
}

// sendCursor gives a viewer whose data channel just opened the current
// pointer, shape included.
func (s *Server) sendCursor(v *viewer) {
	s.cursor.mu.Lock()
	c, ok, seq := s.cursor.cur, s.cursor.set, s.cursor.seq
	s.cursor.mu.Unlock()
	if ok {
		m := s.cursorMessage(c, true)
		m["s"] = seq
		v.sendJSON(m)
	}
}

// cursorMessage puts the position as 0..1 of the monitor, like input, and
// the hotspot in monitor pixels; the page scales the picture to fit.
func (s *Server) cursorMessage(c encoder.CursorUpdate, withShape bool) map[string]any {
	w, h := s.cfg.Session.Size()
	m := map[string]any{"t": "cur", "v": c.Visible, "w": w, "h": h}
	if w > 0 && h > 0 {
		m["x"] = float64(c.X) / float64(w)
		m["y"] = float64(c.Y) / float64(h)
	}
	if c.Visible && c.X >= 0 && c.Y >= 0 && c.X < w && c.Y < h {
		m["hx"], m["hy"] = c.HotX, c.HotY
	} else {
		m["v"] = false // on another monitor
	}
	if withShape && c.PNG != "" {
		m["png"] = c.PNG
	}
	return m
}
