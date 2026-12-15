package server

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
)

type fakeEncoder struct {
	max, last int
	keys      int
}

func (f *fakeEncoder) MaxBitrate() int          { return f.max }
func (f *fakeEncoder) SetBitrate(kbps int) bool { f.last = kbps; return true }
func (f *fakeEncoder) ForceKeyframe() bool      { f.keys++; return true }
func (f *fakeEncoder) Steerable() bool          { return true }

func TestRateControlBacksOffAndRecovers(t *testing.T) {
	s := &Server{}
	enc := &fakeEncoder{max: 4000}
	s.SetEncoder(enc)
	l := &linkStats{}
	now := time.Unix(1_700_000_000, 0)

	// Two reports 100 packets apart; the second says 10% lost.
	l.update(rtcp.ReceptionReport{LastSequenceNumber: 1000}, now)
	l.update(rtcp.ReceptionReport{LastSequenceNumber: 1100, FractionLost: 26}, now)
	if got := s.adjustRate(now, []*linkStats{l}); got != 2800 {
		t.Fatalf("after loss: limit %d, want 2800", got)
	}
	// Still lossy: keeps dropping, but never below the floor (max/8 = 500).
	// The same report twice is one back-off, not two.
	if got := s.adjustRate(now, []*linkStats{l}); got != 2800 {
		t.Fatalf("repeated report: limit %d, want 2800", got)
	}
	seq := uint32(1100)
	for i := 0; i < 20; i++ {
		seq += 100
		l.update(rtcp.ReceptionReport{LastSequenceNumber: seq, FractionLost: 26}, now)
		s.adjustRate(now, []*linkStats{l})
	}
	if s.rate.target != 500 {
		t.Fatalf("floor: limit %d, want 500", s.rate.target)
	}
	// Clean again: holds for a moment, then climbs back to the ceiling.
	l.update(rtcp.ReceptionReport{LastSequenceNumber: seq + 100}, now)
	if got := s.adjustRate(now.Add(time.Second), []*linkStats{l}); got != 500 {
		t.Fatalf("hold: limit %d, want 500", got)
	}
	var got int
	for i := 0; i < 40; i++ {
		at := now.Add(4*time.Second + time.Duration(i)*time.Second)
		l.update(rtcp.ReceptionReport{LastSequenceNumber: seq + 200 + uint32(100*i)}, at)
		got = s.adjustRate(at, []*linkStats{l})
	}
	if got != 4000 || enc.last != 4000 {
		t.Fatalf("recovered limit %d (encoder %d), want 4000", got, enc.last)
	}
}

func TestRateControlRTT(t *testing.T) {
	s := &Server{}
	s.SetEncoder(&fakeEncoder{max: 4000})
	l := &linkStats{}
	now := time.Unix(1_700_000_000, 0)
	report := func(at time.Time, rtt time.Duration, seq uint32) {
		// The browser echoes our sender report time (LSR) and how long it
		// held it (DLSR); what is left is the round trip.
		lsr := compactNTP(at.Add(-rtt - 10*time.Millisecond))
		l.update(rtcp.ReceptionReport{LastSequenceNumber: seq, LastSenderReport: lsr, Delay: 655}, at)
	}
	report(now, 5*time.Millisecond, 100)
	if got := s.adjustRate(now, []*linkStats{l}); got != 4000 {
		t.Fatalf("normal rtt: limit %d, want 4000", got)
	}
	report(now.Add(time.Second), 150*time.Millisecond, 200)
	if got := s.adjustRate(now.Add(time.Second), []*linkStats{l}); got != 2800 {
		t.Fatalf("rtt jump: limit %d, want 2800", got)
	}
}

func TestPictureLossKeyframeRateLimited(t *testing.T) {
	s := &Server{}
	enc := &fakeEncoder{max: 4000}
	s.SetEncoder(enc)
	s.requestKeyframe()
	s.requestKeyframe()
	if enc.keys != 1 {
		t.Fatalf("keyframes = %d, want 1 (at most one per second)", enc.keys)
	}
}
