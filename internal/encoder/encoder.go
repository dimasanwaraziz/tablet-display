// Package encoder turns a display source into an H.264 stream by running a
// gst-launch-1.0 child process.
//
// Running GStreamer as a child process (instead of cgo bindings) keeps the
// Go side pure Go: it cross-compiles, and a crash in a video driver cannot
// take the server down. The child writes GDP-framed buffers (gdppay) to
// stdout, so every read gives us exactly one H.264 access unit with its
// timestamp, without waiting for the next frame to find the boundary.
package encoder

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Frame is one encoded H.264 access unit in Annex-B format.
type Frame struct {
	Data     []byte
	PTS      time.Duration // presentation time from GStreamer; -1 if unknown
	Keyframe bool
}

// Config for the encoder pipeline.
type Config struct {
	Source        string // gst-launch fragment from display.Session
	Width, Height int
	FPS           int
	BitrateKbps   int
	Encoder       string // preset name, see Presets
	// Custom, if set, replaces the encoder element(s) entirely, e.g.
	// "nvh264enc preset=low-latency-hq bitrate=8000".
	Custom string
	// GOP is the keyframe interval in frames. A new viewer has to wait for
	// the next keyframe before the picture shows.
	GOP int
	// PipeWireNode, if set, is read by the encoder's own PipeWire consumer
	// instead of Source, which also reports the cursor (see OnCursor).
	PipeWireNode uint32
}

// CursorUpdate is the PC's pointer on the virtual monitor, sent to the
// tablet so it can draw the cursor itself.
type CursorUpdate struct {
	Visible bool `json:"v"`
	X       int  `json:"x"`
	Y       int  `json:"y"`
	HotX    int  `json:"hx"`
	HotY    int  `json:"hy"`
	// PNG is a base64 PNG of the cursor, set only when its shape changed.
	PNG string `json:"png,omitempty"`
}

// Presets maps encoder names to gst-launch fragments. %[1]d = bitrate kbps,
// %[2]d = GOP length in frames.
var Presets = map[string]string{
	// Software, works everywhere, decent CPU use at 1080p30.
	// pass=qual aims at a fixed picture quality (quantizer 20) and treats
	// bitrate as a ceiling: a busy screen is held to the bitrate, a still
	// or simple one costs only what it needs. Because frames keep coming
	// (once a second on a still screen), a picture that went soft while
	// moving gets sharp again shortly after it stops, like Chrome Remote
	// Desktop.
	// vbv-buf-capacity=100: one frame may hold at most ~100 ms of bitrate.
	// At the default 600 a keyframe reached ~500 KB at 8000 kbps; on Wi-Fi
	// that burst held up the cursor messages behind it for 100-300 ms.
	"x264": "x264enc tune=zerolatency speed-preset=ultrafast pass=qual quantizer=20 bitrate=%[1]d vbv-buf-capacity=100 key-int-max=%[2]d bframes=0",
	// Cisco's software encoder; on Fedora this is often available when x264 isn't.
	"openh264": "openh264enc bitrate=%[1]d000 gop-size=%[2]d complexity=low rate-control=bitrate",
	// Intel/AMD hardware encoding via VA-API (GStreamer 1.22+ "va" plugin).
	"va": "vah264enc bitrate=%[1]d key-int-max=%[2]d b-frames=0",
}

// Pipeline returns the gst-launch pipeline description.
func (c Config) Pipeline() (string, error) {
	enc := c.Custom
	if enc == "" {
		tmpl, ok := Presets[c.Encoder]
		if !ok {
			return "", fmt.Errorf("encoder %q tidak dikenal (pilihan: x264, openh264, va, atau pakai -encoder-pipeline)", c.Encoder)
		}
		enc = fmt.Sprintf(tmpl, c.BitrateKbps, c.GOP)
		// Name the encoder so its bitrate can be changed while it runs.
		name, rest, _ := strings.Cut(enc, " ")
		enc = name + " name=enc " + rest
	}
	// 1. caps right after the source: for a Mutter virtual monitor these
	//    caps decide the monitor's size.
	//    Its max-framerate caps the frame rate; frames only come when the
	//    screen changes, so there is no videorate filling in copies.
	// 2. the leaky queue drops frames instead of adding latency when the
	//    encoder falls behind.
	// 3. constrained-baseline H.264 is what every browser can decode.
	// 4. gdppay frames each access unit for us (see package doc).
	source := c.Source
	if c.PipeWireNode != 0 {
		// Frames come from our own PipeWire consumer (pipewire_linux.go).
		source = fmt.Sprintf(`appsrc name=src is-live=true do-timestamp=true format=time caps="video/x-raw,format=BGRx,width=%d,height=%d,framerate=0/1"`, c.Width, c.Height)
	}
	parts := []string{
		source,
		fmt.Sprintf("video/x-raw,width=%d,height=%d,max-framerate=%d/1", c.Width, c.Height, c.FPS),
	}
	parts = append(parts, c.convert()...)
	parts = append(parts,
		"queue max-size-buffers=2 max-size-bytes=0 max-size-time=0 leaky=downstream",
		enc,
		"video/x-h264,profile=constrained-baseline",
		"h264parse config-interval=-1",
		"video/x-h264,stream-format=byte-stream,alignment=au",
		"gdppay",
		"fdsink name=out fd=1 sync=false",
	)
	return strings.Join(parts, " ! "), nil
}

// convert turns the screen's BGRx frames into what the encoder takes.
// This colour conversion is the heaviest step after encoding, so:
//   - with VA-API it runs on the GPU (vapostproc) and the frames stay in
//     GPU memory all the way into vah264enc;
//   - otherwise videoconvert uses every CPU core (n-threads=0) and skips
//     dithering, which only matters for low bit depths.
func (c Config) convert() []string {
	if c.Custom == "" && c.Encoder == "va" {
		return []string{
			"vapostproc",
			"video/x-raw(memory:VAMemory),format=NV12",
		}
	}
	return []string{
		"videoconvert n-threads=0 dither=none",
		"video/x-raw,format=I420",
	}
}

// Elements lists the GStreamer elements the pipeline uses after the source,
// so a missing plugin can be named before starting.
func (c Config) Elements() ([]string, error) {
	p, err := Config{Width: c.Width, Height: c.Height, FPS: c.FPS, BitrateKbps: c.BitrateKbps,
		Encoder: c.Encoder, Custom: c.Custom, GOP: c.GOP, Source: "SOURCE"}.Pipeline()
	if err == nil && c.PipeWireNode != 0 {
		p = "SOURCE ! appsrc " + p // appsrc comes from gst-plugins-base
	}
	if err != nil {
		return nil, err
	}
	var els []string
	for _, seg := range strings.Split(p, " ! ")[1:] {
		f := strings.Fields(seg)
		if len(f) == 0 || strings.Contains(f[0], "/") {
			continue // caps filter, not an element
		}
		els = append(els, f[0])
	}
	return els, nil
}

// Encoder runs the pipeline in a child process and lets the server steer
// it while it runs: lower or raise the bitrate when the Wi-Fi gets worse or
// better, and ask for a keyframe when a viewer lost packets.
//
// The child is this same binary started again in encoder mode (see
// ChildMain). It loads the GStreamer library itself, so it can change
// element properties while playing, which gst-launch-1.0 cannot. A crash
// in a video driver still only takes the child down. If the library can't
// be loaded, the encoder falls back to gst-launch-1.0 without steering.
type Encoder struct {
	cfg Config

	mu      sync.Mutex
	ctl     io.Writer // control pipe of the running child; nil if none
	kbps    int       // current bitrate limit
	noChild bool      // GStreamer library missing: use gst-launch-1.0

	// OnCursor, if set before Run, gets the PC's pointer when the encoder
	// reads PipeWire itself (Config.PipeWireNode).
	OnCursor func(CursorUpdate)
}

// New returns an encoder for cfg; call Run to start it.
func New(cfg Config) *Encoder { return &Encoder{cfg: cfg, kbps: cfg.BitrateKbps} }

// MaxBitrate is the bitrate from the config, the ceiling for SetBitrate.
func (e *Encoder) MaxBitrate() int { return e.cfg.BitrateKbps }

// SetBitrate changes the bitrate limit in kbps. The running encoder takes it
// at once; a restarted one starts with it. It reports whether a running
// encoder could be told.
func (e *Encoder) SetBitrate(kbps int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.kbps = kbps
	return e.sendLocked(fmt.Sprintf("bitrate %d\n", e.propValue(kbps)))
}

// ForceKeyframe asks the encoder for a keyframe now.
func (e *Encoder) ForceKeyframe() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sendLocked("key\n")
}

// Steerable reports whether bitrate and keyframe requests reach the encoder.
func (e *Encoder) Steerable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ctl != nil && e.cfg.Custom == ""
}

func (e *Encoder) sendLocked(line string) bool {
	if e.ctl == nil {
		return false
	}
	_, err := io.WriteString(e.ctl, line)
	return err == nil
}

// propValue converts kbps into the encoder's own bitrate unit.
func (e *Encoder) propValue(kbps int) int {
	if e.cfg.Encoder == "openh264" {
		return kbps * 1000 // bit/s
	}
	return kbps
}

// Run starts the pipeline and calls onFrame for every access unit until ctx
// is cancelled or the pipeline stops. It returns the error, with
// GStreamer's own messages attached.
func (e *Encoder) Run(ctx context.Context, onFrame func(Frame)) error {
	pipeline, err := e.cfg.Pipeline()
	if err != nil {
		return err
	}
	e.mu.Lock()
	useChild := !e.noChild
	e.mu.Unlock()
	if useChild || e.cfg.PipeWireNode != 0 {
		err, fallback := e.runChild(ctx, pipeline, onFrame)
		if !fallback {
			return err
		}
		if e.cfg.PipeWireNode != 0 {
			return fmt.Errorf("%w (jalankan dengan -cursor-local=false untuk kursor di video)", err)
		}
		log.Printf("encoder: %v; pakai gst-launch-1.0 (bitrate otomatis tidak aktif)", err)
		e.mu.Lock()
		e.noChild = true
		e.mu.Unlock()
	}
	return runLaunch(ctx, pipeline, onFrame)
}

// childNoGst is the child's exit code when the GStreamer library is missing.
const childNoGst = 3

func (e *Encoder) runChild(ctx context.Context, pipeline string, onFrame func(Frame)) (err error, fallback bool) {
	exe, err := os.Executable()
	if err != nil {
		return err, true
	}
	log.Printf("encoder: %s", pipeline)
	cmd := exec.CommandContext(ctx, exe, pipeline)
	cmd.Env = append(os.Environ(), childEnv+"=1")
	if n := e.cfg.PipeWireNode; n != 0 {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%d:%d:%d:%d", childPipeWireEnv, n, e.cfg.Width, e.cfg.Height, e.cfg.FPS))
		// The child writes cursor updates, one JSON object per line, to fd 3.
		cr, cw, err := os.Pipe()
		if err != nil {
			return err, false
		}
		defer cr.Close()
		cmd.ExtraFiles = []*os.File{cw}
		defer cw.Close()
		go readCursorUpdates(cr, e.OnCursor)
	}
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err, false
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err, false
	}
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err, true
	}
	for _, f := range cmd.ExtraFiles {
		f.Close() // the child has its own copy
	}
	e.mu.Lock()
	e.ctl = stdin
	if e.kbps != e.cfg.BitrateKbps {
		e.sendLocked(fmt.Sprintf("bitrate %d\n", e.propValue(e.kbps)))
	}
	e.mu.Unlock()
	frames := 0
	readErr := ReadGDP(stdout, func(f Frame) { frames++; onFrame(f) })
	e.mu.Lock()
	e.ctl = nil
	e.mu.Unlock()
	stdin.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err(), false
	}
	var exitErr *exec.ExitError
	if frames == 0 && errors.As(waitErr, &exitErr) && exitErr.ExitCode() == childNoGst {
		return fmt.Errorf("library GStreamer tidak bisa dimuat (%s)", strings.TrimSpace(stderr.String())), true
	}
	return withStderr(waitErr, readErr, stderr), false
}

func readCursorUpdates(r io.Reader, on func(CursorUpdate)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var line struct {
			CursorUpdate
			Log string `json:"log"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		if line.Log != "" {
			log.Printf("encoder: %s", line.Log)
			continue
		}
		if on != nil {
			on(line.CursorUpdate)
		}
	}
}

// runLaunch runs the pipeline with gst-launch-1.0; nothing can be changed
// while it runs.
func runLaunch(ctx context.Context, pipeline string, onFrame func(Frame)) error {
	log.Printf("encoder: gst-launch-1.0 -q %s", pipeline)
	// gst-launch-1.0 escapes spaces inside each argument, so the pipeline
	// must be passed as separate words, not one string.
	cmd := exec.CommandContext(ctx, "gst-launch-1.0", append([]string{"-q", "-e"}, SplitArgs(pipeline)...)...)
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("gst-launch-1.0 tidak bisa dijalankan (sudah install gstreamer1.0-tools?): %w", err)
	}
	readErr := ReadGDP(stdout, onFrame)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return withStderr(waitErr, readErr, stderr)
}

func withStderr(waitErr, readErr error, stderr *tailBuffer) error {
	if waitErr == nil && readErr != nil && !errors.Is(readErr, io.EOF) {
		waitErr = readErr
	}
	if waitErr == nil {
		waitErr = errors.New("pipeline berhenti")
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("%w\n--- pesan GStreamer ---\n%s", waitErr, msg)
	}
	return waitErr
}

// GDP (GStreamer Data Protocol 1.0) header layout, all big-endian:
//
//	0  version major/minor, flags, padding (4 bytes)
//	4  payload type (uint16): 1 = buffer, 2 = caps, >=64 = event
//	6  payload length (uint32)
//	10 timestamp ns (uint64, all ones = none)
//	18 duration, offset, offset_end (3x uint64)
//	42 buffer flags (uint16)
//	44 padding, header CRC, payload CRC
const (
	gdpHeaderLen           = 62
	gdpTypeBuffer          = 1
	gstBufferFlagDeltaUnit = 1 << 13
	maxFrameBytes          = 32 << 20
)

// ReadGDP reads GDP-framed buffers from r and calls onFrame for every buffer
// payload. Caps and events are skipped.
func ReadGDP(r io.Reader, onFrame func(Frame)) error {
	br := bufio.NewReaderSize(r, 1<<20)
	hdr := make([]byte, gdpHeaderLen)
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			return err
		}
		if hdr[0] != 1 {
			return fmt.Errorf("bukan stream GDP 1.x (versi %d.%d)", hdr[0], hdr[1])
		}
		typ := binary.BigEndian.Uint16(hdr[4:6])
		n := binary.BigEndian.Uint32(hdr[6:10])
		if n > maxFrameBytes {
			return fmt.Errorf("frame GDP terlalu besar: %d byte", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return err
		}
		if typ != gdpTypeBuffer || n == 0 {
			continue
		}
		pts := time.Duration(-1)
		if ts := binary.BigEndian.Uint64(hdr[10:18]); ts != ^uint64(0) {
			pts = time.Duration(ts)
		}
		flags := binary.BigEndian.Uint16(hdr[42:44])
		onFrame(Frame{
			Data:     payload,
			PTS:      pts,
			Keyframe: flags&gstBufferFlagDeltaUnit == 0 || containsIDR(payload),
		})
	}
}

// containsIDR reports whether an Annex-B access unit has an IDR slice.
func containsIDR(au []byte) bool {
	for i := 0; i+3 < len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 {
			if au[i+3]&0x1f == 5 {
				return true
			}
			i += 2
		}
	}
	return false
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// SplitArgs splits a gst-launch description into words like a shell would
// for double quotes: `font-desc="Sans 48"` stays one word, quotes removed.
func SplitArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote, have := false, false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			have = true
		case (r == ' ' || r == '\t' || r == '\n') && !inQuote:
			if have {
				out = append(out, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if have {
		out = append(out, cur.String())
	}
	return out
}
