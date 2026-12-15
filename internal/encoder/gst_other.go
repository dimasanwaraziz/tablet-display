//go:build !linux

package encoder

import "unsafe"

type gstPipeline struct{}

func startGst(string) (*gstPipeline, error)               { return nil, errNoGst }
func (p *gstPipeline) wait() error                        { return errNoGst }
func (p *gstPipeline) element(string) uintptr             { return 0 }
func (p *gstPipeline) setEncoderUint(string, uint32) bool { return false }
func (p *gstPipeline) forceKeyframe() bool                { return false }
func (p *gstPipeline) stop()                              {}
func loadPipeWire() error                                 { return errNoGst }
func runPipeWire(*pwCapture) error                        { return errNoGst }
func readCursor(unsafe.Pointer, int) (Cursor, bool, bool) { return Cursor{}, false, false }

// LocalCursorSupported reports whether the cursor can be drawn on the tablet.
func LocalCursorSupported() error { return errNoGst }

// Cursor is the pointer as the compositor reports it with a frame.
type Cursor struct {
	Visible       bool
	X, Y          int
	HotX, HotY    int
	Image         []byte
	Width, Height int
}

type pwCapture struct {
	node      uint32
	w, h, fps int
	appsrc    uintptr
	onCursor  func(Cursor, bool)
	onError   func(error)
	logf      func(format string, args ...any)
}
