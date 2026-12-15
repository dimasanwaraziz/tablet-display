package server

import (
	"log"
	"sync"
	"time"

	"github.com/pion/rtcp"
)

// EncoderControl is what the server can steer on the running encoder.
type EncoderControl interface {
	MaxBitrate() int          // the -bitrate ceiling, kbps
	SetBitrate(kbps int) bool // change the limit while running
	ForceKeyframe() bool      // ask for a keyframe now
	Steerable() bool          // false when the encoder can't be steered
}

// SetEncoder connects the encoder so the server can lower the bitrate when
// the Wi-Fi gets worse, raise it again when it recovers, and ask for a
// keyframe when a viewer lost a picture.
func (s *Server) SetEncoder(c EncoderControl) {
	s.rate.mu.Lock()
	defer s.rate.mu.Unlock()
	s.rate.ctl = c
	s.rate.target = c.MaxBitrate()
}

// Rate control, in the spirit of Chrome Remote Desktop: every viewer sends
// RTCP receiver reports about once a second. From those come packet loss
// and round-trip time. When either says the Wi-Fi is struggling the
// bitrate limit drops by 30%, so frames stop queueing up; when it's clean
// again the limit climbs back to -bitrate in steps of 15%. With the
// quality-based x264 mode this mostly costs sharpness while moving, not
// smoothness.
const (
	lossBackoff     = 0.04                   // more than 4% lost: back off
	lossClimb       = 0.02                   // under 2%: allowed to climb
	rttBackoff      = 60 * time.Millisecond  // rtt this far above its usual value: back off
	minPacketsForLR = 30                     // fewer packets in a report: loss figure is noise
	holdAfterDrop   = 3 * time.Second        // wait before climbing again
	keyframeEvery   = time.Second            // at most one forced keyframe per second
	reportFresh     = 3 * time.Second        // older reports are ignored
	rttBaselineRise = 500 * time.Microsecond // per report: a lasting rise becomes the new normal
)

type rateControl struct {
	mu        sync.Mutex
	ctl       EncoderControl
	target    int
	holdUntil time.Time
	lastKey   time.Time
}

// linkStats is one viewer's view of the network, from its RTCP reports.
type linkStats struct {
	mu      sync.Mutex
	at      time.Time
	loss    float64 // fraction lost in the last report; -1 if too few packets
	rtt     time.Duration
	baseRTT time.Duration // usual rtt on this link
	lastSeq uint32        // extended highest sequence number in the last report
	haveSeq bool
	used    bool // this report already caused a back-off
}

// readRTCP reads the viewer's RTCP: NACKs are handled by the interceptors;
// here we take loss and rtt from receiver reports, and answer picture loss
// with a keyframe.
func (s *Server) readRTCP(v *viewer, read func() ([]rtcp.Packet, error)) {
	for {
		pkts, err := read()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p := p.(type) {
			case *rtcp.ReceiverReport:
				for _, r := range p.Reports {
					v.link.update(r, time.Now())
				}
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				s.requestKeyframe()
			}
		}
	}
}

func (l *linkStats) update(r rtcp.ReceptionReport, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loss = -1
	if l.haveSeq {
		if expected := r.LastSequenceNumber - l.lastSeq; expected >= minPacketsForLR && expected < 1<<20 {
			l.loss = float64(r.FractionLost) / 256
		}
	}
	l.lastSeq, l.haveSeq = r.LastSequenceNumber, true
	if r.LastSenderReport != 0 {
		// RTT = now - LSR - DLSR, in 1/65536 s (compact NTP).
		d := compactNTP(now) - r.LastSenderReport - r.Delay
		if rtt := time.Duration(d) * time.Second / 65536; rtt >= 0 && rtt < 5*time.Second {
			l.rtt = rtt
			if l.baseRTT == 0 || rtt < l.baseRTT {
				l.baseRTT = rtt
			} else {
				l.baseRTT += rttBaselineRise
			}
		}
	}
	l.at = now
	l.used = false
}

// compactNTP is the middle 32 bits of the NTP timestamp for t.
func compactNTP(t time.Time) uint32 {
	secs := uint64(t.Unix()) + 2208988800
	frac := uint64(t.Nanosecond()) << 32 / 1e9
	return uint32((secs<<32 | frac) >> 16)
}

// congestion reports whether this link is struggling, and whether it is
// clean enough to climb. Stale or empty reports say neither.
func (l *linkStats) congestion(now time.Time) (bad, clean bool, loss float64, rtt time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.at.IsZero() || now.Sub(l.at) > reportFresh {
		return false, true, -1, 0
	}
	bad = l.loss > lossBackoff || (l.rtt > 0 && l.rtt > l.baseRTT+rttBackoff)
	if bad && l.used {
		// One report, one back-off; wait for the next report.
		return false, false, l.loss, l.rtt
	}
	l.used = l.used || bad
	clean = !bad && l.loss < lossClimb
	return bad, clean, l.loss, l.rtt
}

// requestKeyframe forces a keyframe, at most once a second.
func (s *Server) requestKeyframe() {
	s.rate.mu.Lock()
	defer s.rate.mu.Unlock()
	if s.rate.ctl == nil || time.Since(s.rate.lastKey) < keyframeEvery {
		return
	}
	if s.rate.ctl.ForceKeyframe() {
		s.rate.lastKey = time.Now()
	}
}

// adjustRate runs once a second and moves the bitrate limit by the worst
// viewer. It returns the current limit (0 if the encoder can't be steered).
func (s *Server) adjustRate(now time.Time, links []*linkStats) int {
	r := &s.rate
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctl == nil || !r.ctl.Steerable() {
		return 0
	}
	maxKbps := r.ctl.MaxBitrate()
	minKbps := max(maxKbps/8, 300)
	if minKbps > maxKbps {
		minKbps = maxKbps
	}
	bad, clean := false, true
	var worstLoss float64 = -1
	var worstRTT time.Duration
	for _, l := range links {
		b, c, loss, rtt := l.congestion(now)
		bad = bad || b
		clean = clean && c
		worstLoss = max(worstLoss, loss)
		worstRTT = max(worstRTT, rtt)
	}
	next := r.target
	switch {
	case bad:
		next = max(minKbps, r.target*7/10)
		r.holdUntil = now.Add(holdAfterDrop)
	case clean && now.After(r.holdUntil):
		next = min(maxKbps, r.target*115/100+50)
	}
	if next != r.target {
		if r.ctl.SetBitrate(next) {
			if next < r.target {
				log.Printf("Wi-Fi sedang berat (paket hilang %.0f%%, rtt %.0f ms): bitrate turun ke %d kbps",
					max(worstLoss, 0)*100, ms(worstRTT), next)
			} else if next == maxKbps {
				log.Printf("Wi-Fi lega lagi: bitrate kembali ke %d kbps", next)
			}
			r.target = next
		}
	}
	return r.target
}
