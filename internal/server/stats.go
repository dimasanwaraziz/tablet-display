package server

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
	"github.com/pion/webrtc/v4"
)

// encStats measures what the encoder hands to the server, so the tablet can
// tell a slow PC from a slow network.
type encStats struct {
	mu        sync.Mutex
	frames    int
	bytes     int
	last      time.Time     // wall time of the previous frame
	maxGap    time.Duration // longest pause between two frames this period
	lastPTS   time.Duration
	baseLag   time.Duration // smallest (wall - PTS) seen: the pipeline's own offset
	haveBase  bool
	lag       time.Duration // how far the latest frame is behind that best case
	startWall time.Time
}

func (e *encStats) add(now time.Time, f encoder.Frame) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.frames++
	e.bytes += len(f.Data)
	if !e.last.IsZero() {
		if g := now.Sub(e.last); g > e.maxGap {
			e.maxGap = g
		}
	}
	e.last = now
	if f.PTS < 0 {
		return
	}
	if e.startWall.IsZero() || f.PTS < e.lastPTS {
		// First frame, or the encoder restarted and its clock began again.
		e.startWall = now
		e.haveBase = false
	}
	e.lastPTS = f.PTS
	off := now.Sub(e.startWall) - f.PTS
	if !e.haveBase || off < e.baseLag {
		e.baseLag, e.haveBase = off, true
	}
	e.lag = off - e.baseLag
}

// snapshot returns this period's numbers and starts a new period.
func (e *encStats) snapshot(period time.Duration) (fps, kbps float64, maxGap, lag time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sec := period.Seconds()
	fps = float64(e.frames) / sec
	kbps = float64(e.bytes) * 8 / 1000 / sec
	maxGap, lag = e.maxGap, e.lag
	if e.frames == 0 && !e.last.IsZero() {
		maxGap = time.Since(e.last) // nothing came at all this period
	}
	e.frames, e.bytes, e.maxGap = 0, 0, 0
	return
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// statsLoop sends encoder numbers to every viewer once a second.
func (s *Server) statsLoop() {
	const period = time.Second
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		fps, kbps, gap, lag := s.stats.snapshot(period)
		s.mu.Lock()
		vs := make([]*viewer, 0, len(s.viewers))
		links := make([]*linkStats, 0, len(s.viewers))
		for v := range s.viewers {
			vs = append(vs, v)
			links = append(links, &v.link)
		}
		s.mu.Unlock()
		limit := s.adjustRate(time.Now(), links)
		msg := map[string]any{
			"t": "stats", "fps": fps, "target": s.cfg.FPS, "kbps": kbps,
			"gap": ms(gap), "lag": ms(lag), "limit": limit,
		}
		for _, v := range vs {
			v.sendJSON(msg)
		}
	}
}

// sendJSON writes a message on the viewer's data channel if it is open.
func (v *viewer) sendJSON(m any) { v.send(m, false) }

// sendFastJSON prefers the unreliable channel, for messages that a newer
// one replaces (cursor positions).
func (v *viewer) sendFastJSON(m any) { v.send(m, true) }

func (v *viewer) send(m any, fast bool) {
	v.mu.Lock()
	dc := v.dc
	if fast && v.fast != nil && v.fast.ReadyState() == webrtc.DataChannelStateOpen {
		dc = v.fast
	}
	v.mu.Unlock()
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = dc.SendText(string(b))
}
