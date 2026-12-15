package encoder

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image/color"
	"image/png"
	"testing"
	"unsafe"
)

func TestParseVideoFormat(t *testing.T) {
	// A fixed format, as GNOME sends it.
	var p pod
	p.object(spaObjFormat, spaParamFormat, func(key func(uint32)) {
		key(spaFormatMediaType)
		p.id(spaMediaTypeVideo)
		key(spaFormatVideoFormat)
		p.id(spaVideoFormatBGRx)
		key(spaFormatVideoSize)
		p.rect(1280, 800)
		key(spaFormatVideoRate)
		p.frac(0, 1)
	})
	f, w, h, err := parseVideoFormat(p.b)
	if err != nil || f != spaVideoFormatBGRx || w != 1280 || h != 800 {
		t.Fatalf("fixed: %d %dx%d %v", f, w, h, err)
	}

	// Some producers wrap even fixed values in a "none" choice.
	var q pod
	q.object(spaObjFormat, spaParamFormat, func(key func(uint32)) {
		key(spaFormatVideoFormat)
		q.choice(0, spaTypeId, 4, 1, func() { q.u32(spaVideoFormatBGRA) })
		key(spaFormatVideoSize)
		q.choice(0, spaTypeRectangle, 8, 1, func() { q.u32(640); q.u32(360) })
	})
	f, w, h, err = parseVideoFormat(q.b)
	if err != nil || f != spaVideoFormatBGRA || w != 640 || h != 360 {
		t.Fatalf("choice: %d %dx%d %v", f, w, h, err)
	}

	if _, _, _, err := parseVideoFormat(q.b[:12]); err == nil {
		t.Fatal("truncated pod accepted")
	}
}

func TestEnumFormatIsWellFormed(t *testing.T) {
	b := videoEnumFormat(1920, 1080, 60)
	le := binary.LittleEndian
	if le.Uint32(b[4:]) != spaTypeObject || int(le.Uint32(b))+8 != len(b) {
		t.Fatalf("bad object header: size %d, len %d", le.Uint32(b), len(b))
	}
	// Walk the properties: each one's pod must fit and keys must be the
	// ones we wrote, in order.
	var keys []uint32
	for off := 16; off < len(b); {
		keys = append(keys, le.Uint32(b[off:]))
		size := int(le.Uint32(b[off+8:]))
		off += 16 + (size+7)&^7
		if off > len(b) {
			t.Fatalf("property overruns the object at %d", off)
		}
	}
	want := []uint32{spaFormatMediaType, spaFormatMediaSubtype, spaFormatVideoFormat, spaFormatVideoSize, spaFormatVideoRate, spaFormatVideoMaxRate}
	if len(keys) != len(want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("keys %v, want %v", keys, want)
		}
	}
	for _, p := range bufferParams() {
		if int(le.Uint32(p))+8 > len(p) || le.Uint32(p[4:]) != spaTypeObject {
			t.Fatalf("bad param %x", p)
		}
	}
}

// cursorMeta lays out a spa_meta_cursor with an optional w x h bitmap.
func cursorMeta(id uint32, x, y, hx, hy int32, format uint32, w, h int, pix []byte) []byte {
	le := binary.LittleEndian
	n := spaMetaCursorSize
	if w > 0 || pix != nil {
		n = int(cursorMetaSize(w, h))
	}
	m := make([]byte, n)
	le.PutUint32(m[0:], id)
	le.PutUint32(m[8:], uint32(x))
	le.PutUint32(m[12:], uint32(y))
	le.PutUint32(m[16:], uint32(hx))
	le.PutUint32(m[20:], uint32(hy))
	if n > spaMetaCursorSize {
		le.PutUint32(m[24:], spaMetaCursorSize)
		bm := m[spaMetaCursorSize:]
		le.PutUint32(bm[0:], format)
		le.PutUint32(bm[4:], uint32(w))
		le.PutUint32(bm[8:], uint32(h))
		le.PutUint32(bm[12:], uint32(w*4))
		le.PutUint32(bm[16:], spaMetaBitmapSize)
		copy(bm[spaMetaBitmapSize:], pix)
	}
	return m
}

func TestReadCursor(t *testing.T) {
	// 2x1 BGRA sprite: opaque red, then half-transparent premultiplied blue.
	pix := []byte{0, 0, 255, 255, 64, 0, 0, 128}
	m := cursorMeta(7, 100, -3, 2, 1, spaVideoFormatBGRA, 2, 1, pix)
	c, changed, ok := readCursor(unsafe.Pointer(&m[0]), len(m))
	if !ok || !changed || !c.Visible || c.X != 100 || c.Y != -3 || c.HotX != 2 || c.HotY != 1 || c.Width != 2 || c.Height != 1 {
		t.Fatalf("sprite: %+v changed %v ok %v", c, changed, ok)
	}
	if !bytes.Equal(c.Image, []byte{255, 0, 0, 255, 0, 0, 64, 128}) {
		t.Fatalf("pixels %v", c.Image)
	}
	img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, bytes.NewReader([]byte(encodeCursorPNG(c)))))
	if err != nil {
		t.Fatal(err)
	}
	if px := color.NRGBAModel.Convert(img.At(1, 0)).(color.NRGBA); px.A != 128 || px.B < 120 || px.R != 0 || px.G != 0 {
		t.Fatalf("un-premultiplied pixel %+v", px)
	}

	// Position only: no bitmap.
	m = cursorMeta(7, 5, 6, 0, 0, 0, 0, 0, nil)
	c, changed, ok = readCursor(unsafe.Pointer(&m[0]), len(m))
	if !ok || changed || !c.Visible || c.X != 5 || c.Image != nil {
		t.Fatalf("position: %+v changed %v ok %v", c, changed, ok)
	}

	// Empty sprite: an app hid the pointer.
	m = cursorMeta(7, 5, 6, 0, 0, spaVideoFormatRGBA, 0, 0, []byte{})
	c, _, ok = readCursor(unsafe.Pointer(&m[0]), len(m))
	if !ok || c.Visible {
		t.Fatalf("hidden: %+v ok %v", c, ok)
	}

	// id 0: no cursor on this monitor.
	m = cursorMeta(0, 5, 6, 0, 0, 0, 0, 0, nil)
	if c, _, ok = readCursor(unsafe.Pointer(&m[0]), len(m)); !ok || c.Visible {
		t.Fatalf("off monitor: %+v ok %v", c, ok)
	}

	// A bitmap that claims more than the meta holds is ignored.
	m = cursorMeta(7, 1, 1, 0, 0, spaVideoFormatRGBA, 2, 2, make([]byte, 16))
	binary.LittleEndian.PutUint32(m[spaMetaCursorSize+8:], 300)
	if _, changed, ok = readCursor(unsafe.Pointer(&m[0]), len(m)); !ok || changed {
		t.Fatalf("oversized bitmap accepted")
	}
}
