// Package display defines the OS-specific part of tablet-display: creating a
// virtual monitor, describing how to capture it, and injecting input into it.
//
// Everything else (encoding, WebRTC, the web page) is shared across platforms.
// A new platform (Windows, macOS, KDE, ...) only needs a new Backend.
package display

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// CursorMode controls how the mouse cursor shows up in the captured video.
type CursorMode int

const (
	CursorHidden   CursorMode = iota // cursor not drawn
	CursorEmbedded                   // cursor drawn into the video frames
	// CursorMetadata leaves the cursor out of the frames and sends its
	// position and shape alongside them, so the tablet can draw it at once.
	CursorMetadata
)

// PipeWireSession is a Session whose video is a PipeWire stream that the
// encoder can read itself (needed for CursorMetadata).
type PipeWireSession interface {
	PipeWireNode() uint32
}

// Options configures a new virtual display.
type Options struct {
	Width, Height int // size of the virtual monitor in pixels
	FPS           int // target frame rate
	Cursor        CursorMode
	EnableInput   bool // whether the session should accept injected input
}

func (o Options) Validate() error {
	if o.Width < 320 || o.Height < 240 || o.Width > 7680 || o.Height > 4320 {
		return fmt.Errorf("ukuran layar tidak masuk akal: %dx%d", o.Width, o.Height)
	}
	if o.FPS < 1 || o.FPS > 120 {
		return fmt.Errorf("fps harus 1..120, dapat %d", o.FPS)
	}
	return nil
}

// Session is a live virtual monitor. Closing it removes the monitor.
type Session interface {
	// GStreamerSource returns a gst-launch fragment that produces raw video
	// and ends with an element (not caps: gst-launch rejects two caps in a row)
	// of the virtual monitor, e.g. "pipewiresrc path=42 ...". The encoder
	// appends caps, conversion and encoding after it.
	GStreamerSource() string
	// Size is the negotiated size of the virtual monitor.
	Size() (width, height int)
	// Input returns the input injector, or nil when input is disabled or
	// unsupported.
	Input() Input
	// Done is closed when the compositor ends the session on its own
	// (for example after the user logs out or revokes sharing).
	Done() <-chan struct{}
	Close() error
}

// Button is a pointer button.
type Button int

const (
	ButtonLeft Button = iota
	ButtonMiddle
	ButtonRight
)

// Input injects pointer and touch events. Coordinates are in pixels of the
// virtual monitor, with (0,0) at its top-left corner.
type Input interface {
	PointerMove(x, y float64) error
	PointerButton(b Button, pressed bool) error
	// Scroll sends discrete wheel steps; positive dy scrolls down.
	Scroll(dx, dy int) error
	TouchDown(slot uint32, x, y float64) error
	TouchMove(slot uint32, x, y float64) error
	TouchUp(slot uint32) error
}

// Backend creates virtual displays on one kind of desktop.
type Backend interface {
	Name() string
	// Available reports whether this backend can run in the current
	// environment. The error explains why not.
	Available() error
	Open(ctx context.Context, opts Options) (Session, error)
}

var (
	mu       sync.Mutex
	backends = map[string]Backend{}
	// order of auto-detection; earlier wins
	priority = map[string]int{}
)

// Register makes a backend available. prio decides auto-detection order
// (lower first). Backends call this from init().
func Register(b Backend, prio int) {
	mu.Lock()
	defer mu.Unlock()
	backends[b.Name()] = b
	priority[b.Name()] = prio
}

// Get returns a backend by name. "auto" picks the first available one.
func Get(name string) (Backend, error) {
	mu.Lock()
	defer mu.Unlock()
	if name != "auto" {
		b, ok := backends[name]
		if !ok {
			return nil, fmt.Errorf("backend %q tidak dikenal (pilihan: %v)", name, namesLocked())
		}
		return b, nil
	}
	var errs []error
	for _, n := range namesLocked() {
		b := backends[n]
		if n == "test" { // never auto-select the test pattern
			continue
		}
		if err := b.Available(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		return b, nil
	}
	return nil, fmt.Errorf("tidak ada backend yang cocok untuk desktop ini: %w", errors.Join(errs...))
}

// Names lists registered backends in auto-detection order.
func Names() []string {
	mu.Lock()
	defer mu.Unlock()
	return namesLocked()
}

func namesLocked() []string {
	out := make([]string, 0, len(backends))
	for n := range backends {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if priority[out[i]] != priority[out[j]] {
			return priority[out[i]] < priority[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}
