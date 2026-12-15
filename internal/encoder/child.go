package encoder

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	// childEnv marks the process as the encoder child (see Encoder).
	childEnv = "TABLET_DISPLAY_ENCODER_CHILD"
	// childPipeWireEnv is "node:width:height:fps" when the child reads
	// PipeWire itself.
	childPipeWireEnv = "TABLET_DISPLAY_PIPEWIRE"
)

// errNoGst means the GStreamer (or PipeWire) library could not be loaded.
var errNoGst = errors.New("GStreamer tidak tersedia")

// IsChild reports whether this process was started as the encoder child.
func IsChild() bool { return os.Getenv(childEnv) == "1" }

// ChildMain runs the encoder child: it plays the pipeline given as the first
// argument, writing GDP frames to stdout, and takes commands on stdin, one
// per line: "bitrate N" (the encoder's own unit) and "key". With
// TABLET_DISPLAY_PIPEWIRE set it also reads the screen from PipeWire and
// writes cursor updates to fd 3. It returns the process exit code.
func ChildMain() int {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "pipeline tidak diberikan")
		return 2
	}
	var pwc *pwCapture
	if spec := os.Getenv(childPipeWireEnv); spec != "" {
		var err error
		if pwc, err = parsePipeWireSpec(spec); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err := loadPipeWire(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return childNoGst
		}
	}
	p, err := startGst(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errNoGst) {
			return childNoGst
		}
		return 1
	}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			switch {
			case len(f) == 2 && f[0] == "bitrate":
				if n, err := strconv.ParseUint(f[1], 10, 32); err == nil && n > 0 {
					p.setEncoderUint("bitrate", uint32(n))
				}
			case len(f) == 1 && f[0] == "key":
				p.forceKeyframe()
			}
		}
		// The parent closed the pipe: it is gone or stopping us.
		p.stop()
		os.Exit(0)
	}()
	if pwc != nil {
		pwc.appsrc = p.element("src")
		if pwc.appsrc == 0 {
			fmt.Fprintln(os.Stderr, "pipeline tidak punya appsrc bernama src")
			return 1
		}
		out := newCursorWriter(os.NewFile(3, "cursor"))
		pwc.onCursor = out.write
		pwc.logf = out.logf
		pwc.onError = func(err error) {
			fmt.Fprintln(os.Stderr, err)
			p.stop()
			os.Exit(1)
		}
		go func() {
			err := runPipeWire(pwc)
			pwc.onError(err)
		}()
	}
	err = p.wait()
	p.stop()
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func parsePipeWireSpec(spec string) (*pwCapture, error) {
	f := strings.Split(spec, ":")
	var v [4]int
	if len(f) != 4 {
		return nil, fmt.Errorf("%s tidak valid: %q", childPipeWireEnv, spec)
	}
	for i := range f {
		n, err := strconv.Atoi(f[i])
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%s tidak valid: %q", childPipeWireEnv, spec)
		}
		v[i] = n
	}
	return &pwCapture{node: uint32(v[0]), w: v[1], h: v[2], fps: v[3]}, nil
}

// cursorWriter sends cursor updates to the parent, one JSON line each.
type cursorWriter struct {
	mu sync.Mutex
	f  *os.File
}

func newCursorWriter(f *os.File) *cursorWriter { return &cursorWriter{f: f} }

// logf sends a line for the parent's log (the child's stderr is only shown
// when it fails).
func (w *cursorWriter) logf(format string, args ...any) {
	b, err := json.Marshal(map[string]string{"log": fmt.Sprintf(format, args...)})
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.f.Write(append(b, '\n'))
}

func (w *cursorWriter) write(c Cursor, shapeChanged bool) {
	u := CursorUpdate{Visible: c.Visible, X: c.X, Y: c.Y, HotX: c.HotX, HotY: c.HotY}
	if shapeChanged && c.Image != nil {
		u.PNG = encodeCursorPNG(c)
	}
	b, err := json.Marshal(u)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.f.Write(append(b, '\n'))
}

// encodeCursorPNG turns the cursor's RGBA bitmap into a base64 PNG for the
// web page. GNOME's cursor bitmaps are premultiplied; PNG is not.
func encodeCursorPNG(c Cursor) string {
	img := image.NewNRGBA(image.Rect(0, 0, c.Width, c.Height))
	for i := 0; i+3 < len(c.Image); i += 4 {
		r, g, b, a := c.Image[i], c.Image[i+1], c.Image[i+2], c.Image[i+3]
		if a > 0 && a < 255 {
			r = byte(min(255, int(r)*255/int(a)))
			g = byte(min(255, int(g)*255/int(a)))
			b = byte(min(255, int(b)*255/int(a)))
		}
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, a
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}
