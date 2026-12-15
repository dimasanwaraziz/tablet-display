//go:build linux

package encoder

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// A tiny binding to the GStreamer C library, loaded at run time with purego
// so the binary stays pure Go (no cgo) and still cross-compiles. Only what
// the encoder child process needs: build a pipeline from a gst-launch
// description, change the encoder's bitrate while it runs, ask for a
// keyframe, and wait for errors.

var (
	gstOnce     sync.Once
	gstInitOnce sync.Once
	gstErr      error

	gstInit                 func(argc, argv uintptr)
	gstParseLaunch          func(desc string, err *unsafe.Pointer) uintptr
	gstBinGetByName         func(bin uintptr, name string) uintptr
	gstElementSetState      func(el uintptr, state int32) int32
	gstElementGetBus        func(el uintptr) uintptr
	gstElementSendEvent     func(el uintptr, ev uintptr) int32
	gstBusTimedPopFiltered  func(bus uintptr, timeout uint64, types int32) unsafe.Pointer
	gstMessageParseError    func(msg unsafe.Pointer, gerr, debug *unsafe.Pointer)
	gstMiniObjectUnref      func(obj unsafe.Pointer)
	gstObjectUnref          func(obj uintptr)
	gValueInit              func(v unsafe.Pointer, gtype uintptr) unsafe.Pointer
	gValueSetUint           func(v unsafe.Pointer, x uint32)
	gValueUnset             func(v unsafe.Pointer)
	gObjectSetProperty      func(obj uintptr, name string, v unsafe.Pointer)
	gErrorFree              func(gerr unsafe.Pointer)
	gFree                   func(p unsafe.Pointer)
	gstVideoEventForceKeyUp func(runningTime uint64, allHeaders int32, count uint32) uintptr
)

const (
	gstStateNull    = 1
	gstStatePlaying = 4
	gstStateFailure = 0

	gstMessageEOS   = 1 << 0
	gstMessageError = 1 << 1

	gstClockTimeNone = ^uint64(0)
	gTypeUint        = 7 << 2 // G_TYPE_UINT, a fundamental type id

	// GstMessage starts with a 64-byte GstMiniObject; its type follows.
	gstMessageTypeOffset = 64
)

// loadGst opens the GStreamer libraries once.
func loadGst() error {
	gstOnce.Do(func() {
		open := func(names ...string) (uintptr, error) {
			var errs []string
			for _, n := range names {
				h, err := purego.Dlopen(n, purego.RTLD_NOW|purego.RTLD_GLOBAL)
				if err == nil {
					return h, nil
				}
				errs = append(errs, err.Error())
			}
			return 0, errors.New(strings.Join(errs, "; "))
		}
		core, err := open("libgstreamer-1.0.so.0", "libgstreamer-1.0.so")
		if err != nil {
			gstErr = fmt.Errorf("%w: libgstreamer-1.0 tidak ditemukan: %v", errNoGst, err)
			return
		}
		video, err := open("libgstvideo-1.0.so.0", "libgstvideo-1.0.so")
		if err != nil {
			gstErr = fmt.Errorf("%w: libgstvideo-1.0 tidak ditemukan: %v", errNoGst, err)
			return
		}
		// GLib/GObject symbols come in with libgstreamer (RTLD_GLOBAL).
		gobject, err := open("libgobject-2.0.so.0", "libgobject-2.0.so")
		if err != nil {
			gstErr = fmt.Errorf("%w: libgobject-2.0 tidak ditemukan: %v", errNoGst, err)
			return
		}
		glib, err := open("libglib-2.0.so.0", "libglib-2.0.so")
		if err != nil {
			gstErr = fmt.Errorf("%w: libglib-2.0 tidak ditemukan: %v", errNoGst, err)
			return
		}
		defer func() {
			if r := recover(); r != nil {
				gstErr = fmt.Errorf("%w: fungsi GStreamer tidak lengkap: %v", errNoGst, r)
			}
		}()
		purego.RegisterLibFunc(&gstInit, core, "gst_init")
		purego.RegisterLibFunc(&gstParseLaunch, core, "gst_parse_launch")
		purego.RegisterLibFunc(&gstBinGetByName, core, "gst_bin_get_by_name")
		purego.RegisterLibFunc(&gstElementSetState, core, "gst_element_set_state")
		purego.RegisterLibFunc(&gstElementGetBus, core, "gst_element_get_bus")
		purego.RegisterLibFunc(&gstElementSendEvent, core, "gst_element_send_event")
		purego.RegisterLibFunc(&gstBusTimedPopFiltered, core, "gst_bus_timed_pop_filtered")
		purego.RegisterLibFunc(&gstMessageParseError, core, "gst_message_parse_error")
		purego.RegisterLibFunc(&gstMiniObjectUnref, core, "gst_mini_object_unref")
		purego.RegisterLibFunc(&gstObjectUnref, core, "gst_object_unref")
		purego.RegisterLibFunc(&gstVideoEventForceKeyUp, video, "gst_video_event_new_upstream_force_key_unit")
		purego.RegisterLibFunc(&gValueInit, gobject, "g_value_init")
		purego.RegisterLibFunc(&gValueSetUint, gobject, "g_value_set_uint")
		purego.RegisterLibFunc(&gValueUnset, gobject, "g_value_unset")
		purego.RegisterLibFunc(&gObjectSetProperty, gobject, "g_object_set_property")
		purego.RegisterLibFunc(&gErrorFree, glib, "g_error_free")
		purego.RegisterLibFunc(&gFree, glib, "g_free")
	})
	return gstErr
}

// gstPipeline is a running pipeline built from a gst-launch description.
type gstPipeline struct {
	pipe uintptr
	enc  uintptr // element named "enc", 0 if none
	out  uintptr // element named "out", 0 if none
	mu   sync.Mutex
}

func startGst(desc string) (*gstPipeline, error) {
	if err := loadGst(); err != nil {
		return nil, err
	}
	gstInitOnce.Do(func() { gstInit(0, 0) }) // only in the encoder process
	var gerr unsafe.Pointer
	pipe := gstParseLaunch(desc, &gerr)
	if gerr != nil {
		msg := gErrorMessage(gerr)
		gErrorFree(gerr)
		if pipe == 0 {
			return nil, fmt.Errorf("pipeline tidak valid: %s", msg)
		}
		// A recoverable warning (e.g. an unknown property); go on.
	}
	if pipe == 0 {
		return nil, errors.New("pipeline tidak valid")
	}
	p := &gstPipeline{pipe: pipe,
		enc: gstBinGetByName(pipe, "enc"),
		out: gstBinGetByName(pipe, "out")}
	if gstElementSetState(pipe, gstStatePlaying) == gstStateFailure {
		p.stop()
		return nil, errors.New("pipeline gagal dijalankan")
	}
	return p, nil
}

// wait blocks until the pipeline posts an error or end-of-stream.
func (p *gstPipeline) wait() error {
	bus := gstElementGetBus(p.pipe)
	defer gstObjectUnref(bus)
	msg := gstBusTimedPopFiltered(bus, gstClockTimeNone, gstMessageError|gstMessageEOS)
	if msg == nil {
		return errors.New("bus GStreamer tertutup")
	}
	defer gstMiniObjectUnref(msg)
	typ := *(*int32)(unsafe.Add(msg, gstMessageTypeOffset))
	if typ&gstMessageError == 0 {
		return errors.New("pipeline selesai (EOS)")
	}
	var gerr, debug unsafe.Pointer
	gstMessageParseError(msg, &gerr, &debug)
	text := gErrorMessage(gerr)
	if gerr != nil {
		gErrorFree(gerr)
	}
	if debug != nil {
		text += "\n" + cString(debug)
		gFree(debug)
	}
	return errors.New(text)
}

// element returns the pipeline's element with that name (a new reference),
// or 0.
func (p *gstPipeline) element(name string) uintptr {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pipe == 0 {
		return 0
	}
	return gstBinGetByName(p.pipe, name)
}

// setUint sets an unsigned integer property on the encoder element.
func (p *gstPipeline) setEncoderUint(name string, v uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.enc == 0 {
		return false
	}
	var gv [3]uint64 // GValue: GType + two-word union
	gValueInit(unsafe.Pointer(&gv[0]), gTypeUint)
	gValueSetUint(unsafe.Pointer(&gv[0]), v)
	gObjectSetProperty(p.enc, name, unsafe.Pointer(&gv[0]))
	gValueUnset(unsafe.Pointer(&gv[0]))
	return true
}

// forceKeyframe asks the encoder for a keyframe with fresh SPS/PPS. The
// event travels upstream from the sink to the encoder.
func (p *gstPipeline) forceKeyframe() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.out == 0 {
		return false
	}
	ev := gstVideoEventForceKeyUp(gstClockTimeNone, 1, 0)
	return gstElementSendEvent(p.out, ev) != 0
}

func (p *gstPipeline) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pipe == 0 {
		return
	}
	gstElementSetState(p.pipe, gstStateNull)
	for _, el := range []uintptr{p.enc, p.out} {
		if el != 0 {
			gstObjectUnref(el)
		}
	}
	gstObjectUnref(p.pipe)
	p.pipe, p.enc, p.out = 0, 0, 0
}

// gErrorMessage reads GError.message (domain uint32, code int32, message *char).
func gErrorMessage(gerr unsafe.Pointer) string {
	if gerr == nil {
		return "kesalahan GStreamer"
	}
	return cString(*(*unsafe.Pointer)(unsafe.Add(gerr, 8)))
}

func cString(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	var b []byte
	for i := 0; ; i++ {
		c := *(*byte)(unsafe.Add(p, i))
		if c == 0 {
			break
		}
		b = append(b, c)
	}
	return string(b)
}
