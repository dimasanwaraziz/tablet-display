// Package testsrc is a fake display backend that streams GStreamer's test
// pattern instead of a real virtual monitor. Use it (-backend test) to check
// the encoder, network and tablet browser without touching the desktop.
package testsrc

import (
	"context"
	"fmt"
	"log"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
)

type Backend struct{}

func init() { display.Register(Backend{}, 100) }

func (Backend) Name() string     { return "test" }
func (Backend) Available() error { return nil }

func (Backend) Open(_ context.Context, opts display.Options) (display.Session, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	return &session{opts: opts, done: make(chan struct{})}, nil
}

type session struct {
	opts display.Options
	done chan struct{}
}

func (s *session) GStreamerSource() string {
	return fmt.Sprintf("videotestsrc is-live=true pattern=ball ! video/x-raw,framerate=%d/1 ! timeoverlay font-desc=\"Sans 48\"", s.opts.FPS)
}
func (s *session) Size() (int, int) { return s.opts.Width, s.opts.Height }
func (s *session) Input() display.Input {
	if !s.opts.EnableInput {
		return nil
	}
	return logInput{}
}
func (s *session) Done() <-chan struct{} { return s.done }
func (s *session) Close() error          { return nil }

// logInput prints input events instead of injecting them, so you can check
// the tablet's touch path without a real virtual monitor.
type logInput struct{}

func (logInput) PointerMove(x, y float64) error {
	log.Printf("test input: move %.0f,%.0f", x, y)
	return nil
}
func (logInput) PointerButton(b display.Button, p bool) error {
	log.Printf("test input: button %d pressed=%v", b, p)
	return nil
}
func (logInput) Scroll(dx, dy int) error { log.Printf("test input: scroll %d,%d", dx, dy); return nil }
func (logInput) TouchDown(slot uint32, x, y float64) error {
	log.Printf("test input: touch %d down %.0f,%.0f", slot, x, y)
	return nil
}
func (logInput) TouchMove(slot uint32, x, y float64) error {
	log.Printf("test input: touch %d move %.0f,%.0f", slot, x, y)
	return nil
}
func (logInput) TouchUp(slot uint32) error { log.Printf("test input: touch %d up", slot); return nil }
