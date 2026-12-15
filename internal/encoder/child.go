package encoder

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// childEnv marks the process as the encoder child (see Encoder).
const childEnv = "TABLET_DISPLAY_ENCODER_CHILD"

// errNoGst means the GStreamer library could not be loaded.
var errNoGst = errors.New("GStreamer tidak tersedia")

// IsChild reports whether this process was started as the encoder child.
func IsChild() bool { return os.Getenv(childEnv) == "1" }

// ChildMain runs the encoder child: it plays the pipeline given as the first
// argument, writing GDP frames to stdout, and takes commands on stdin, one
// per line: "bitrate N" (the encoder's own unit) and "key". It returns the
// process exit code.
func ChildMain() int {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "pipeline tidak diberikan")
		return 2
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
	err = p.wait()
	p.stop()
	fmt.Fprintln(os.Stderr, err)
	return 1
}
