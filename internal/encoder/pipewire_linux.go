//go:build linux

package encoder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// A PipeWire video consumer loaded at run time with purego. It replaces
// GStreamer's pipewiresrc for one reason: pipewiresrc drops the cursor
// metadata GNOME sends with each frame. With the cursor kept out of the
// video (cursor-mode "metadata"), the tablet draws the cursor itself from
// that metadata, so the pointer moves without waiting for a video frame,
// and its shape (arrow, text, resize) still follows the PC, as in Chrome
// Remote Desktop.
//
// Struct layouts and constants below are from the PipeWire 0.3/1.x C
// headers (spa/buffer, spa/param, spa/pod, pipewire/stream.h). They are
// part of PipeWire's stable ABI.

var (
	pwOnce sync.Once
	pwErr  error

	pwInit                func(argc, argv uintptr)
	pwMainLoopNew         func(props uintptr) uintptr
	pwMainLoopGetLoop     func(loop uintptr) uintptr
	pwMainLoopRun         func(loop uintptr) int32
	pwMainLoopQuit        func(loop uintptr) int32
	pwPropertiesNewString func(s string) uintptr
	pwStreamNewSimple     func(loop uintptr, name string, props uintptr, events unsafe.Pointer, data uintptr) uintptr
	pwStreamConnect       func(stream uintptr, direction uint32, target uint32, flags uint32, params unsafe.Pointer, n uint32) int32
	pwStreamDequeue       func(stream uintptr) unsafe.Pointer
	pwStreamQueue         func(stream uintptr, buf unsafe.Pointer) int32
	pwStreamUpdateParams  func(stream uintptr, params unsafe.Pointer, n uint32) int32

	gstBufferNewAllocate func(allocator uintptr, size uint64, params uintptr) uintptr
	gstBufferFill        func(buf uintptr, offset uint64, src unsafe.Pointer, size uint64) uint64
	gstBufferCopy        func(buf uintptr) uintptr
	gstMiniObjectUnrefP  func(obj uintptr)
	gstAppSrcPushBuffer  func(src uintptr, buf uintptr) int32
)

// loadPipeWire opens libpipewire and the extra GStreamer calls that feed
// frames into appsrc.
func loadPipeWire() error {
	if err := loadGst(); err != nil {
		return err
	}
	pwOnce.Do(func() {
		pw, err := purego.Dlopen("libpipewire-0.3.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pwErr = fmt.Errorf("%w: libpipewire-0.3 tidak ditemukan: %v", errNoGst, err)
			return
		}
		core, _ := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		app, err := purego.Dlopen("libgstapp-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pwErr = fmt.Errorf("%w: libgstapp-1.0 tidak ditemukan: %v", errNoGst, err)
			return
		}
		defer func() {
			if r := recover(); r != nil {
				pwErr = fmt.Errorf("%w: fungsi PipeWire tidak lengkap: %v", errNoGst, r)
			}
		}()
		purego.RegisterLibFunc(&pwInit, pw, "pw_init")
		purego.RegisterLibFunc(&pwMainLoopNew, pw, "pw_main_loop_new")
		purego.RegisterLibFunc(&pwMainLoopGetLoop, pw, "pw_main_loop_get_loop")
		purego.RegisterLibFunc(&pwMainLoopRun, pw, "pw_main_loop_run")
		purego.RegisterLibFunc(&pwMainLoopQuit, pw, "pw_main_loop_quit")
		purego.RegisterLibFunc(&pwPropertiesNewString, pw, "pw_properties_new_string")
		purego.RegisterLibFunc(&pwStreamNewSimple, pw, "pw_stream_new_simple")
		purego.RegisterLibFunc(&pwStreamConnect, pw, "pw_stream_connect")
		purego.RegisterLibFunc(&pwStreamDequeue, pw, "pw_stream_dequeue_buffer")
		purego.RegisterLibFunc(&pwStreamQueue, pw, "pw_stream_queue_buffer")
		purego.RegisterLibFunc(&pwStreamUpdateParams, pw, "pw_stream_update_params")
		purego.RegisterLibFunc(&gstBufferNewAllocate, core, "gst_buffer_new_allocate")
		purego.RegisterLibFunc(&gstBufferFill, core, "gst_buffer_fill")
		purego.RegisterLibFunc(&gstBufferCopy, core, "gst_buffer_copy")
		purego.RegisterLibFunc(&gstMiniObjectUnrefP, core, "gst_mini_object_unref")
		purego.RegisterLibFunc(&gstAppSrcPushBuffer, app, "gst_app_src_push_buffer")
		pwInit(0, 0)
	})
	return pwErr
}

// LocalCursorSupported reports whether this machine can run the PipeWire
// consumer, i.e. whether the cursor can be drawn on the tablet.
func LocalCursorSupported() error { return loadPipeWire() }

// SPA / PipeWire constants.
const (
	spaTypeId        = 3
	spaTypeInt       = 4
	spaTypeRectangle = 10
	spaTypeFraction  = 11
	spaTypeObject    = 15
	spaTypeChoice    = 19

	spaChoiceRange = 1
	spaChoiceEnum  = 3

	spaObjFormat  = 0x40003
	spaObjBuffers = 0x40004
	spaObjMeta    = 0x40005

	spaParamEnumFormat = 3
	spaParamFormat     = 4
	spaParamBuffers    = 5
	spaParamMeta       = 6

	spaFormatMediaType    = 1
	spaFormatMediaSubtype = 2
	spaFormatVideoFormat  = 0x20001
	spaFormatVideoSize    = 0x20003
	spaFormatVideoRate    = 0x20004
	spaFormatVideoMaxRate = 0x20005
	spaMediaTypeVideo     = 2
	spaMediaSubtypeRaw    = 1

	spaVideoFormatRGBx = 7
	spaVideoFormatBGRx = 8
	spaVideoFormatRGBA = 11
	spaVideoFormatBGRA = 12
	spaVideoFormatARGB = 13
	spaVideoFormatABGR = 14

	spaParamBuffersBuffers  = 1
	spaParamBuffersBlocks   = 2
	spaParamBuffersDataType = 6
	spaDataMemPtr           = 1
	spaDataMemFd            = 2

	spaParamMetaType = 1
	spaParamMetaSize = 2
	spaMetaHeader    = 1
	spaMetaCursor    = 5

	spaChunkFlagCorrupted = 1

	pwDirectionInput     = 0
	pwStreamFlagAutoconn = 1 << 0
	pwStreamFlagMapBufs  = 1 << 2

	pwStreamStateError = -1

	// sizeof(struct spa_meta_cursor) and sizeof(struct spa_meta_bitmap).
	spaMetaCursorSize = 28
	spaMetaBitmapSize = 20
)

// cursorMetaSize is the room for a cursor meta with a w x h RGBA bitmap.
func cursorMetaSize(w, h int) int32 { return int32(spaMetaCursorSize + spaMetaBitmapSize + w*h*4) }

// pod builds SPA pods, PipeWire's binary format for parameters.
type pod struct{ b []byte }

func (p *pod) u32(v uint32) { p.b = binary.LittleEndian.AppendUint32(p.b, v) }
func (p *pod) pad() {
	for len(p.b)%8 != 0 {
		p.b = append(p.b, 0)
	}
}

// value appends one complete pod (header + body).
func (p *pod) id(v uint32)   { p.u32(4); p.u32(spaTypeId); p.u32(v); p.u32(0) }
func (p *pod) int(v int32)   { p.u32(4); p.u32(spaTypeInt); p.u32(uint32(v)); p.u32(0) }
func (p *pod) rect(w, h int) { p.u32(8); p.u32(spaTypeRectangle); p.u32(uint32(w)); p.u32(uint32(h)) }
func (p *pod) frac(n, d int) { p.u32(8); p.u32(spaTypeFraction); p.u32(uint32(n)); p.u32(uint32(d)) }

// choice appends a choice pod whose children are childType values of
// childSize bytes each, written by vals.
func (p *pod) choice(kind, childType, childSize uint32, n int, vals func()) {
	start := len(p.b)
	p.u32(0) // size, patched below
	p.u32(spaTypeChoice)
	p.u32(kind)
	p.u32(0) // flags
	p.u32(childSize)
	p.u32(childType)
	vals()
	_ = n
	binary.LittleEndian.PutUint32(p.b[start:], uint32(len(p.b)-start-8))
	p.pad()
}

// object wraps properties written by props into an object pod.
func (p *pod) object(objType, paramID uint32, props func(key func(k uint32))) {
	start := len(p.b)
	p.u32(0)
	p.u32(spaTypeObject)
	p.u32(objType)
	p.u32(paramID)
	props(func(k uint32) { p.u32(k); p.u32(0) })
	binary.LittleEndian.PutUint32(p.b[start:], uint32(len(p.b)-start-8))
}

func videoEnumFormat(w, h, fps int) []byte {
	var p pod
	p.object(spaObjFormat, spaParamEnumFormat, func(key func(uint32)) {
		key(spaFormatMediaType)
		p.id(spaMediaTypeVideo)
		key(spaFormatMediaSubtype)
		p.id(spaMediaSubtypeRaw)
		key(spaFormatVideoFormat)
		formats := []uint32{spaVideoFormatBGRx, spaVideoFormatBGRx, spaVideoFormatBGRA}
		p.choice(spaChoiceEnum, spaTypeId, 4, len(formats), func() {
			for _, f := range formats {
				p.u32(f)
			}
		})
		// The size we ask for is the size of the virtual monitor.
		key(spaFormatVideoSize)
		p.rect(w, h)
		// 0/1 is "variable" (frames only on change), which is what GNOME
		// offers; accept fixed rates too.
		key(spaFormatVideoRate)
		p.choice(spaChoiceRange, spaTypeFraction, 8, 3, func() {
			for _, f := range [][2]int{{0, 1}, {0, 1}, {1000, 1}} {
				p.u32(uint32(f[0]))
				p.u32(uint32(f[1]))
			}
		})
		key(spaFormatVideoMaxRate)
		p.choice(spaChoiceRange, spaTypeFraction, 8, 3, func() {
			for _, f := range [][2]int{{fps, 1}, {1, 1}, {fps, 1}} {
				p.u32(uint32(f[0]))
				p.u32(uint32(f[1]))
			}
		})
	})
	return p.b
}

func bufferParams() [][]byte {
	var buffers, header, cursor pod
	buffers.object(spaObjBuffers, spaParamBuffers, func(key func(uint32)) {
		key(spaParamBuffersBuffers)
		buffers.choice(spaChoiceRange, spaTypeInt, 4, 3, func() { buffers.u32(8); buffers.u32(2); buffers.u32(16) })
		key(spaParamBuffersBlocks)
		buffers.int(1)
		// Shared memory we can read; no DMA-BUF (GPU memory) here.
		key(spaParamBuffersDataType)
		buffers.int(1<<spaDataMemFd | 1<<spaDataMemPtr)
	})
	header.object(spaObjMeta, spaParamMeta, func(key func(uint32)) {
		key(spaParamMetaType)
		header.id(spaMetaHeader)
		key(spaParamMetaSize)
		header.int(32) // sizeof(struct spa_meta_header)
	})
	cursor.object(spaObjMeta, spaParamMeta, func(key func(uint32)) {
		key(spaParamMetaType)
		cursor.id(spaMetaCursor)
		key(spaParamMetaSize)
		// The same fixed size GNOME offers: it writes cursors up to
		// 384x384 without checking the room it has.
		cursor.int(cursorMetaSize(384, 384))
	})
	return [][]byte{buffers.b, header.b, cursor.b}
}

// parseVideoFormat reads the negotiated format and size from a Format pod.
func parseVideoFormat(b []byte) (format uint32, w, h int, err error) {
	le := binary.LittleEndian
	if len(b) < 16 || le.Uint32(b[4:]) != spaTypeObject {
		return 0, 0, 0, errors.New("format bukan objek")
	}
	end := 8 + int(le.Uint32(b))
	if end > len(b) {
		return 0, 0, 0, errors.New("format terpotong")
	}
	for off := 16; off+16 <= end; {
		key := le.Uint32(b[off:])
		size := int(le.Uint32(b[off+8:]))
		typ := le.Uint32(b[off+12:])
		body := b[off+16 : min(end, off+16+size)]
		if typ == spaTypeChoice && len(body) >= 16 {
			// A choice's first value is its default (or only) value.
			typ, body = le.Uint32(body[12:]), body[16:]
		}
		switch {
		case key == spaFormatVideoFormat && typ == spaTypeId && len(body) >= 4:
			format = le.Uint32(body)
		case key == spaFormatVideoSize && typ == spaTypeRectangle && len(body) >= 8:
			w, h = int(le.Uint32(body)), int(le.Uint32(body[4:]))
		}
		off += 16 + (size+7)&^7
	}
	if format == 0 || w == 0 || h == 0 {
		return 0, 0, 0, fmt.Errorf("format video tidak lengkap (format %d, %dx%d)", format, w, h)
	}
	return format, w, h, nil
}

// Cursor is the pointer as GNOME reports it with a frame.
type Cursor struct {
	Visible bool
	X, Y    int // position in the virtual monitor's pixels
	HotX    int
	HotY    int
	// Image is set when the cursor's shape changed: width x height RGBA.
	Image         []byte
	Width, Height int
}

// readCursor reads a struct spa_meta_cursor (and its bitmap) from meta
// memory of size n. ok is false when the meta is absent or invalid.
func readCursor(meta unsafe.Pointer, n int) (c Cursor, changed bool, ok bool) {
	if meta == nil || n < spaMetaCursorSize {
		return c, false, false
	}
	m := unsafe.Slice((*byte)(meta), n)
	le := binary.LittleEndian
	id := le.Uint32(m[0:])
	if id == 0 { // no cursor on this monitor
		return Cursor{}, false, true
	}
	c.Visible = true
	c.X, c.Y = int(int32(le.Uint32(m[8:]))), int(int32(le.Uint32(m[12:])))
	c.HotX, c.HotY = int(int32(le.Uint32(m[16:]))), int(int32(le.Uint32(m[20:])))
	bo := int(le.Uint32(m[24:]))
	if bo < spaMetaCursorSize || bo+spaMetaBitmapSize > n {
		return c, false, true // position only
	}
	bm := m[bo:]
	format := le.Uint32(bm[0:])
	w, h := int(le.Uint32(bm[4:])), int(le.Uint32(bm[8:]))
	stride := int(int32(le.Uint32(bm[12:])))
	po := int(le.Uint32(bm[16:]))
	if w == 0 || h == 0 {
		// An empty sprite: the application hid the pointer.
		c.Visible = false
		return c, true, true
	}
	if stride < w*4 || bo+po+stride*(h-1)+w*4 > n || w > 512 || h > 512 {
		return c, false, true
	}
	img := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		row := m[bo+po+y*stride : bo+po+y*stride+w*4]
		out := img[y*w*4 : (y+1)*w*4]
		for x := 0; x < w; x++ {
			p := row[x*4 : x*4+4]
			var r, g, b, a byte
			switch format {
			case spaVideoFormatRGBA:
				r, g, b, a = p[0], p[1], p[2], p[3]
			case spaVideoFormatBGRA:
				b, g, r, a = p[0], p[1], p[2], p[3]
			case spaVideoFormatARGB:
				a, r, g, b = p[0], p[1], p[2], p[3]
			case spaVideoFormatABGR:
				a, b, g, r = p[0], p[1], p[2], p[3]
			default:
				return c, false, true // unknown pixel format
			}
			out[x*4], out[x*4+1], out[x*4+2], out[x*4+3] = r, g, b, a
		}
	}
	c.Image, c.Width, c.Height = img, w, h
	return c, true, true
}

// pwCapture receives frames from a PipeWire node, pushes them into an
// appsrc, and reports the cursor.
type pwCapture struct {
	node          uint32
	w, h, fps     int
	appsrc        uintptr
	onCursor      func(Cursor, bool)
	onError       func(error)
	logf          func(format string, args ...any) // notes for the user's log
	checkedMetas  bool
	sawCursor     bool
	sawVisible    bool
	sawHidden     bool
	hotX, hotY    int // GNOME sends the hotspot only with a new picture
	loop, stream  uintptr
	format        uint32
	fw, fh        int
	events        []uintptr // C struct pw_stream_events, kept alive
	mu            sync.Mutex
	pending       uintptr // a frame waiting for its turn (see offer)
	armed         bool
	last          uintptr // last pushed GstBuffer (our reference)
	lastAt        time.Time
	lastCursorVis bool
	lastX, lastY  int
}

// pw_stream_events (PW_VERSION_STREAM_EVENTS 2): version, then callbacks.
const (
	evVersion = iota
	evDestroy
	evStateChanged
	evControlInfo
	evIOChanged
	evParamChanged
	evAddBuffer
	evRemoveBuffer
	evProcess
	evDrained
	evCommand
	evTriggerDone
	evCount
)

// The callbacks are created once per process (purego callbacks are never
// freed) and find the capture through this pointer.
var (
	pwCallbacksOnce sync.Once
	pwStateCB       uintptr
	pwParamCB       uintptr
	pwProcessCB     uintptr
	activeCapture   *pwCapture
)

func runPipeWire(c *pwCapture) error {
	if err := loadPipeWire(); err != nil {
		return err
	}
	pwCallbacksOnce.Do(func() {
		pwStateCB = purego.NewCallback(func(data, old, state uintptr, errMsg unsafe.Pointer) {
			if debugPW {
				fmt.Fprintf(os.Stderr, "pipewire: state %d -> %d %s\n", int32(old), int32(state), cString(errMsg))
			}
			if int32(state) == pwStreamStateError && activeCapture != nil {
				activeCapture.onError(fmt.Errorf("stream PipeWire error: %s", cString(errMsg)))
				pwMainLoopQuit(activeCapture.loop)
			}
		})
		pwParamCB = purego.NewCallback(func(data, id uintptr, param unsafe.Pointer) {
			if activeCapture != nil {
				activeCapture.paramChanged(uint32(id), param)
			}
		})
		pwProcessCB = purego.NewCallback(func(data uintptr) {
			if activeCapture != nil {
				activeCapture.process()
			}
		})
	})
	// PipeWire calls back on the thread that runs its loop: keep it ours.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	activeCapture = c

	c.loop = pwMainLoopNew(0)
	if c.loop == 0 {
		return errors.New("pw_main_loop_new gagal")
	}
	c.events = make([]uintptr, evCount)
	c.events[evVersion] = 2
	c.events[evStateChanged] = pwStateCB
	c.events[evParamChanged] = pwParamCB
	c.events[evProcess] = pwProcessCB
	props := pwPropertiesNewString("media.type=Video media.category=Capture media.role=Screen")
	c.stream = pwStreamNewSimple(pwMainLoopGetLoop(c.loop), "tablet-display", props, unsafe.Pointer(&c.events[0]), 0)
	if c.stream == 0 {
		return errors.New("pw_stream_new_simple gagal (PipeWire tidak berjalan?)")
	}
	// GNOME sends the cursor only as often as frames, so ask for at least
	// 60 a second: at 30 a PC touchpad moves the tablet's cursor in steps.
	// offer still encodes no more than c.fps.
	format := videoEnumFormat(c.w, c.h, max(c.fps, 60))
	params := []unsafe.Pointer{unsafe.Pointer(&format[0])}
	if r := pwStreamConnect(c.stream, pwDirectionInput, c.node, pwStreamFlagAutoconn|pwStreamFlagMapBufs, unsafe.Pointer(&params[0]), 1); r < 0 {
		return fmt.Errorf("pw_stream_connect ke node %d gagal (%d)", c.node, r)
	}
	go c.keepalive()
	runtime.KeepAlive(format)
	pwMainLoopRun(c.loop)
	return errors.New("loop PipeWire berhenti")
}

func (c *pwCapture) paramChanged(id uint32, param unsafe.Pointer) {
	if id != spaParamFormat || param == nil {
		return
	}
	size := 8 + int(*(*uint32)(param))
	format, w, h, err := parseVideoFormat(unsafe.Slice((*byte)(param), size))
	if err != nil {
		c.onError(err)
		return
	}
	c.format, c.fw, c.fh = format, w, h
	ps := bufferParams()
	ptrs := make([]unsafe.Pointer, len(ps))
	for i := range ps {
		ptrs[i] = unsafe.Pointer(&ps[i][0])
	}
	pwStreamUpdateParams(c.stream, unsafe.Pointer(&ptrs[0]), uint32(len(ptrs)))
	runtime.KeepAlive(ps)
}

// struct pw_buffer { struct spa_buffer *buffer; ... }
// struct spa_buffer { uint32 n_metas, n_datas; spa_meta *metas; spa_data *datas; }
// struct spa_meta { uint32 type, size; void *data; }                       (16 bytes)
// struct spa_data { uint32 type, flags; int64 fd; uint32 mapoffset, maxsize;
//
//	void *data; struct spa_chunk *chunk; }                 (40 bytes)
//
// struct spa_chunk { uint32 offset, size; int32 stride, flags; }
var debugPW = os.Getenv("TABLET_DISPLAY_DEBUG") != ""

func (c *pwCapture) process() {
	var newest unsafe.Pointer
	for {
		b := pwStreamDequeue(c.stream)
		if b == nil {
			break
		}
		// Every buffer may carry a new cursor shape, so read them all.
		c.readCursorMetas(b)
		if newest != nil {
			pwStreamQueue(c.stream, newest) // only the newest frame matters
		}
		newest = b
	}
	if newest == nil {
		return
	}
	if debugPW {
		fmt.Fprintf(os.Stderr, "pipewire: process\n")
	}
	defer pwStreamQueue(c.stream, newest)
	sb := *(*unsafe.Pointer)(newest)
	nDatas := *(*uint32)(unsafe.Add(sb, 4))
	datas := *(*unsafe.Pointer)(unsafe.Add(sb, 16))
	if nDatas == 0 {
		return
	}

	d := datas
	data := *(*unsafe.Pointer)(unsafe.Add(d, 24))
	chunk := *(*unsafe.Pointer)(unsafe.Add(d, 32))
	if data == nil || chunk == nil {
		return
	}
	offset := *(*uint32)(chunk)
	size := *(*uint32)(unsafe.Add(chunk, 4))
	stride := int(*(*int32)(unsafe.Add(chunk, 8)))
	flags := *(*int32)(unsafe.Add(chunk, 12))
	if size == 0 || flags&spaChunkFlagCorrupted != 0 {
		return // a cursor-only update: no new picture
	}
	row := c.fw * 4
	if stride <= 0 {
		stride = row
	}
	if int(size) < stride*(c.fh-1)+row {
		return
	}
	src := unsafe.Add(data, offset)
	buf := gstBufferNewAllocate(0, uint64(row*c.fh), 0)
	if stride == row {
		gstBufferFill(buf, 0, src, uint64(row*c.fh))
	} else {
		for y := 0; y < c.fh; y++ {
			gstBufferFill(buf, uint64(y*row), unsafe.Add(src, y*stride), uint64(row))
		}
	}
	c.offer(buf)
}

// offer passes a frame on, but never faster than the chosen frame rate:
// GNOME keeps to maxFramerate, other producers may not. A frame that
// comes too early waits for its turn, and a newer one replaces it, so the
// last picture of a burst is never lost.
func (c *pwCapture) offer(buf uintptr) {
	c.mu.Lock()
	wait := time.Duration(0)
	if c.fps > 0 {
		wait = time.Second/time.Duration(c.fps)*9/10 - time.Since(c.lastAt)
	}
	if wait <= 0 && c.pending == 0 {
		c.mu.Unlock()
		c.push(buf)
		return
	}
	if c.pending != 0 {
		gstMiniObjectUnrefP(c.pending)
	}
	c.pending = buf
	if !c.armed {
		c.armed = true
		time.AfterFunc(max(wait, 0), c.flush)
	}
	c.mu.Unlock()
}

func (c *pwCapture) flush() {
	c.mu.Lock()
	buf := c.pending
	c.pending, c.armed = 0, false
	c.mu.Unlock()
	if buf != 0 {
		c.push(buf)
	}
}

// readCursorMetas reports the cursor carried by one PipeWire buffer.
func (c *pwCapture) readCursorMetas(pwBuf unsafe.Pointer) {
	sb := *(*unsafe.Pointer)(pwBuf)
	nMetas := *(*uint32)(sb)
	metas := *(*unsafe.Pointer)(unsafe.Add(sb, 8))
	if !c.checkedMetas && c.logf != nil {
		c.checkedMetas = true
		size := -1
		for i := uint32(0); i < nMetas; i++ {
			m := unsafe.Add(metas, 16*uintptr(i))
			if *(*uint32)(m) == spaMetaCursor {
				size = int(*(*uint32)(unsafe.Add(m, 4)))
			}
		}
		if size < 0 {
			c.logf("kursor: GNOME tidak menyertakan data kursor di frame (%d meta); jalankan dengan -cursor-local=false", nMetas)
		} else {
			c.logf("kursor: frame dari GNOME membawa data kursor (%d byte)", size)
		}
	}
	for i := uint32(0); i < nMetas; i++ {
		m := unsafe.Add(metas, 16*uintptr(i))
		if *(*uint32)(m) != spaMetaCursor {
			continue
		}
		cur, changed, ok := readCursor(*(*unsafe.Pointer)(unsafe.Add(m, 8)), int(*(*uint32)(unsafe.Add(m, 4))))
		if ok && cur.Visible {
			if changed {
				c.hotX, c.hotY = cur.HotX, cur.HotY
			} else {
				cur.HotX, cur.HotY = c.hotX, c.hotY
			}
		}
		if ok && c.logf != nil && !c.sawCursor {
			c.sawCursor = true
			switch {
			case !cur.Visible:
				c.logf("kursor: GNOME melaporkan kursor tidak ada di monitor ini (pindahkan mouse PC ke monitor tablet)")
			case cur.Image != nil:
				c.logf("kursor: data pertama dari GNOME, posisi %d,%d, gambar %dx%d", cur.X, cur.Y, cur.Width, cur.Height)
			default:
				c.logf("kursor: data pertama dari GNOME, posisi %d,%d, belum ada gambar", cur.X, cur.Y)
			}
		}
		if ok && c.logf != nil && c.sawCursor && !c.sawVisible && cur.Visible {
			c.sawVisible = true
			if c.sawHidden {
				c.logf("kursor: masuk ke monitor tablet di %d,%d", cur.X, cur.Y)
			}
		}
		if ok && !cur.Visible {
			c.sawHidden = true
		}
		if ok && (changed || cur.Visible != c.lastCursorVis || cur.X != c.lastX || cur.Y != c.lastY) {
			c.lastCursorVis, c.lastX, c.lastY = cur.Visible, cur.X, cur.Y
			c.onCursor(cur, changed)
		}
	}
}

// push sends a frame into the pipeline and keeps it for keepalive.
func (c *pwCapture) push(buf uintptr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last != 0 {
		gstMiniObjectUnrefP(c.last)
	}
	c.last, c.lastAt = buf, time.Now()
	gstAppSrcPushBuffer(c.appsrc, gstBufferCopy(buf))
}

// keepalive repeats the last frame once a second while the screen is
// still, like pipewiresrc's keepalive-time: it lets the encoder sharpen a
// still picture and keeps the stream alive.
func (c *pwCapture) keepalive() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		c.mu.Lock()
		if c.last != 0 && time.Since(c.lastAt) >= time.Second {
			c.lastAt = time.Now()
			gstAppSrcPushBuffer(c.appsrc, gstBufferCopy(c.last))
		}
		c.mu.Unlock()
	}
}
