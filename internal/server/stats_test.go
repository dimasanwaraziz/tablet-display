package server

import (
	"testing"
	"time"

	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
)

func TestEncStatsLagAndGap(t *testing.T) {
	var e encStats
	t0 := time.Unix(1000, 0)
	frame := func(wall, pts time.Duration) {
		e.add(t0.Add(wall), encoder.Frame{Data: make([]byte, 1000), PTS: pts})
	}
	// On time for 3 frames, then the 4th arrives 120 ms late.
	frame(0, 0)
	frame(33*time.Millisecond, 33*time.Millisecond)
	frame(66*time.Millisecond, 66*time.Millisecond)
	frame(220*time.Millisecond, 100*time.Millisecond)

	fps, kbps, gap, lag := e.snapshot(time.Second)
	if fps != 4 || kbps != 32 {
		t.Fatalf("fps %v kbps %v, want 4 and 32", fps, kbps)
	}
	if gap != 154*time.Millisecond {
		t.Fatalf("gap = %v, want 154ms", gap)
	}
	if lag != 120*time.Millisecond {
		t.Fatalf("lag = %v, want 120ms", lag)
	}

	// Encoder restart: PTS starts again from 0, so the baseline resets.
	frame(2*time.Second, 0)
	if _, _, _, lag := e.snapshot(time.Second); lag != 0 {
		t.Fatalf("lag after restart = %v, want 0", lag)
	}
}
