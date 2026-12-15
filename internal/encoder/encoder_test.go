package encoder

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
)

func TestSplitArgs(t *testing.T) {
	got := SplitArgs(`a ! timeoverlay font-desc="Sans 48"  ! b`)
	want := []string{"a", "!", "timeoverlay", "font-desc=Sans 48", "!", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func gdp(typ uint16, ts uint64, flags uint16, payload []byte) []byte {
	h := make([]byte, gdpHeaderLen)
	h[0] = 1
	binary.BigEndian.PutUint16(h[4:], typ)
	binary.BigEndian.PutUint32(h[6:], uint32(len(payload)))
	binary.BigEndian.PutUint64(h[10:], ts)
	binary.BigEndian.PutUint16(h[42:], flags)
	return append(h, payload...)
}

func TestReadGDP(t *testing.T) {
	var in bytes.Buffer
	in.Write(gdp(2, ^uint64(0), 0, []byte("video/x-h264")))               // caps: skipped
	in.Write(gdp(1, 1000, 0, []byte{0, 0, 0, 1, 0x65, 1}))                // keyframe
	in.Write(gdp(1, 2000, gstBufferFlagDeltaUnit, []byte{0, 0, 1, 0x41})) // delta
	var frames []Frame
	err := ReadGDP(&in, func(f Frame) { frames = append(frames, f) })
	if err == nil || len(frames) != 2 {
		t.Fatalf("frames=%d err=%v", len(frames), err)
	}
	if !frames[0].Keyframe || frames[1].Keyframe || frames[1].PTS != 2000 {
		t.Fatalf("bad frames: %+v", frames)
	}
}
