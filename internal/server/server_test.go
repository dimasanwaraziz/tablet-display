package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
	"github.com/dimasanwaraziz/tablet-display/internal/server"
)

// fakeSession streams GStreamer's test pattern and records injected input.
type fakeSession struct {
	w, h int
	mu   sync.Mutex
	evs  []string
}

func (f *fakeSession) GStreamerSource() string {
	return "videotestsrc is-live=true pattern=ball"
}
func (f *fakeSession) Size() (int, int)      { return f.w, f.h }
func (f *fakeSession) Input() display.Input  { return f }
func (f *fakeSession) Done() <-chan struct{} { return nil }
func (f *fakeSession) Close() error          { return nil }
func (f *fakeSession) rec(s string) error {
	f.mu.Lock()
	f.evs = append(f.evs, s)
	f.mu.Unlock()
	return nil
}
func (f *fakeSession) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.evs...)
}
func (f *fakeSession) PointerMove(x, y float64) error            { return f.rec("move") }
func (f *fakeSession) PointerButton(display.Button, bool) error  { return f.rec("button") }
func (f *fakeSession) Scroll(dx, dy int) error                   { return f.rec("scroll") }
func (f *fakeSession) TouchDown(slot uint32, x, y float64) error { return f.rec("down") }
func (f *fakeSession) TouchMove(slot uint32, x, y float64) error { return f.rec("touchmove") }
func (f *fakeSession) TouchUp(slot uint32) error                 { return f.rec("up") }

// TestMain lets this test binary act as the encoder child process, the
// way the real binary does.
func TestMain(m *testing.M) {
	if encoder.IsChild() {
		os.Exit(encoder.ChildMain())
	}
	os.Exit(m.Run())
}

// TestEndToEnd runs the real GStreamer encoder with a test pattern, serves
// it over WebRTC, connects a pion client the same way the web page does,
// checks that H.264 keyframes and frames arrive, and sends touch input back.
func TestEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("gst-launch-1.0 not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sess := &fakeSession{w: 640, h: 360}
	srv, err := server.New(server.Config{Token: "secret", UDPPort: 18787, FPS: 30, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	// A long GOP, so a keyframe after a picture-loss request can only come
	// from that request.
	enc := encoder.New(encoder.Config{
		Source: sess.GStreamerSource(), Width: 640, Height: 360, FPS: 30,
		BitrateKbps: 1000, Encoder: "x264", GOP: 600,
	})
	srv.SetEncoder(enc)
	go func() {
		err := enc.Run(ctx, srv.WriteFrame)
		if ctx.Err() == nil {
			t.Errorf("encoder: %v", err)
		}
	}()
	hs := httptest.NewServer(srv)
	defer hs.Close()

	// Wrong token is refused.
	if r, err := http.Get(hs.URL + "/api/info?k=nope"); err != nil || r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %v %v", r.StatusCode, err)
	}
	// Page is served.
	if r, err := http.Get(hs.URL + "/"); err != nil || r.StatusCode != 200 {
		t.Fatalf("index: %v %v", r.StatusCode, err)
	}

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	dc, err := pc.CreateDataChannel("input", nil)
	if err != nil {
		t.Fatal(err)
	}
	dcOpen := make(chan struct{})
	dc.OnOpen(func() { close(dcOpen) })
	unordered, maxRetransmits := false, uint16(0)
	fast, err := pc.CreateDataChannel("fast", &webrtc.DataChannelInit{Ordered: &unordered, MaxRetransmits: &maxRetransmits})
	if err != nil {
		t.Fatal(err)
	}
	fastOpen := make(chan struct{})
	fast.OnOpen(func() { close(fastOpen) })
	fromServer := make(chan map[string]any, 16)
	var fastMsgs atomic.Int32
	onMsg := func(viaFast bool) func(webrtc.DataChannelMessage) {
		return func(msg webrtc.DataChannelMessage) {
			var m map[string]any
			if json.Unmarshal(msg.Data, &m) == nil {
				if viaFast {
					fastMsgs.Add(1)
				}
				select {
				case fromServer <- m:
				default:
				}
			}
		}
	}
	dc.OnMessage(onMsg(false))
	fast.OnMessage(onMsg(true))

	type stats struct{ frames, keyframes int }
	got := make(chan stats, 1)
	var keyframes atomic.Int32
	var mediaSSRC atomic.Uint32
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		mediaSSRC.Store(uint32(tr.SSRC()))
		var st stats
		sent := false
		var h264 codecs.H264Packet
		var au []byte
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			nal, err := h264.Unmarshal(pkt.Payload)
			if err != nil {
				continue
			}
			au = append(au, nal...)
			if pkt.Marker { // end of access unit
				st.frames++
				if bytes.Contains(au, []byte{0, 0, 0, 1, 0x65}) || bytes.Contains(au, []byte{0, 0, 1, 0x65}) {
					st.keyframes++
					keyframes.Add(1)
				}
				au = au[:0]
				if st.keyframes >= 1 && st.frames >= 15 && !sent {
					got <- st
					sent = true
				}
			}
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	body, _ := json.Marshal(pc.LocalDescription())
	resp, err := http.Post(hs.URL+"/api/offer?k=secret", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("offer: %v %v", resp.Status, err)
	}
	var answer webrtc.SessionDescription
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	if err := pc.SetRemoteDescription(answer); err != nil {
		t.Fatal(err)
	}

	select {
	case st := <-got:
		t.Logf("received %d frames, %d keyframes", st.frames, st.keyframes)
	case <-ctx.Done():
		t.Fatal("no video frames received")
	}

	// A picture-loss report makes the encoder send a keyframe at once.
	if !enc.Steerable() {
		t.Fatal("encoder child is not steerable")
	}
	before := keyframes.Load()
	if err := pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: mediaSSRC.Load()}}); err != nil {
		t.Fatal(err)
	}
	deadline0 := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline0) && keyframes.Load() == before {
		time.Sleep(20 * time.Millisecond)
	}
	if keyframes.Load() == before {
		t.Fatal("no keyframe after picture loss indication")
	}
	// Lowering the bitrate while running is accepted.
	if !enc.SetBitrate(500) {
		t.Fatal("SetBitrate not delivered to the encoder")
	}

	select {
	case <-dcOpen:
	case <-ctx.Done():
		t.Fatal("data channel did not open")
	}
	for _, m := range []string{
		`{"t":"td","id":5,"x":0.5,"y":0.5}`,
		`{"t":"tm","id":5,"x":0.6,"y":0.5}`,
		`{"t":"tu","id":5}`,
		`{"t":"pd","b":0,"x":0.1,"y":0.1}`,
	} {
		if err := dc.SendText(m); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	want := []string{"down", "touchmove", "up", "move", "button"}
	for time.Now().Before(deadline) && len(sess.events()) < len(want) {
		time.Sleep(50 * time.Millisecond)
	}
	if evs := sess.events(); len(evs) != len(want) {
		t.Fatalf("input events = %v, want %v", evs, want)
	} else {
		for i := range want {
			if evs[i] != want[i] {
				t.Fatalf("input events = %v, want %v", evs, want)
			}
		}
	}
	if n := srv.Viewers(); n != 1 {
		t.Fatalf("viewers = %d, want 1", n)
	}

	// Debug numbers: a ping is answered, and encoder stats arrive every second.
	if err := dc.SendText(`{"t":"ping","c":42.5}`); err != nil {
		t.Fatal(err)
	}
	var gotPong, gotStats bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !(gotPong && gotStats) {
		select {
		case m := <-fromServer:
			switch m["t"] {
			case "pong":
				if m["c"] != 42.5 {
					t.Fatalf("pong = %v, want c 42.5", m)
				}
				gotPong = true
			case "stats":
				if fps, _ := m["fps"].(float64); fps <= 0 {
					t.Fatalf("stats with no frames: %v", m)
				}
				if limit, _ := m["limit"].(float64); limit <= 0 {
					t.Fatalf("stats without a bitrate limit: %v", m)
				}
				t.Logf("stats: %v", m)
				gotStats = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !gotPong || !gotStats {
		t.Fatalf("pong %v, stats %v", gotPong, gotStats)
	}

	// The PC's cursor: its picture comes once (reliably), then only
	// positions (on the fast channel).
	select {
	case <-fastOpen:
	case <-time.After(3 * time.Second):
		t.Fatal("fast data channel did not open")
	}
	srv.SetCursor(encoder.CursorUpdate{Visible: true, X: sess.w / 2, Y: sess.h / 4, HotX: 3, HotY: 4, PNG: "aGk="})
	srv.SetCursor(encoder.CursorUpdate{Visible: true, X: sess.w / 4, Y: sess.h / 2, HotX: 3, HotY: 4})
	srv.SetCursor(encoder.CursorUpdate{Visible: true, X: sess.w + 5, Y: 0}) // on another monitor
	var curs []map[string]any
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(curs) < 3 {
		select {
		case m := <-fromServer:
			if m["t"] == "cur" {
				curs = append(curs, m)
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if len(curs) != 3 {
		t.Fatalf("cursor messages = %v, want 3", curs)
	}
	// Two channels: put them back in the order they were sent.
	sort.Slice(curs, func(i, j int) bool { return curs[i]["s"].(float64) < curs[j]["s"].(float64) })
	if curs[0]["png"] != "aGk=" || curs[0]["x"] != 0.5 || curs[0]["y"] != 0.25 || curs[0]["hx"] != 3.0 || curs[0]["v"] != true {
		t.Fatalf("first cursor = %v", curs[0])
	}
	if _, ok := curs[1]["png"]; ok || curs[1]["x"] != 0.25 || curs[1]["y"] != 0.5 {
		t.Fatalf("second cursor = %v (picture should not repeat)", curs[1])
	}
	if curs[2]["v"] != false {
		t.Fatalf("cursor off this monitor should be hidden: %v", curs[2])
	}
	if n := fastMsgs.Load(); n < 2 {
		t.Fatalf("%d cursor positions on the fast channel, want 2", n)
	}

}

// TestIdleViewerGetsPicture: frames only come when the screen changes, so a
// viewer that joins while the screen is still must get the cached frames
// since the last keyframe right away instead of waiting for the next one.
func TestIdleViewerGetsPicture(t *testing.T) {
	sess := &fakeSession{w: 640, h: 360}
	srv, err := server.New(server.Config{UDPPort: 18788, FPS: 30, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	nal := func(typ byte) []byte { return []byte{0, 0, 0, 1, typ, 0x88, 0x84, 0x21, 0xa0} }
	srv.WriteFrame(encoder.Frame{Data: nal(0x65), PTS: 0, Keyframe: true})
	srv.WriteFrame(encoder.Frame{Data: nal(0x41), PTS: 33 * time.Millisecond})
	srv.WriteFrame(encoder.Frame{Data: nal(0x41), PTS: 66 * time.Millisecond})
	// ...and then the screen stays still: no more frames.

	hs := httptest.NewServer(srv)
	defer hs.Close()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.CreateDataChannel("input", nil); err != nil {
		t.Fatal(err)
	}
	type rtpFrame struct {
		typ byte
		ts  uint32
	}
	types := make(chan rtpFrame, 8)
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		var h264 codecs.H264Packet
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			b, err := h264.Unmarshal(pkt.Payload)
			if err != nil || len(b) < 5 {
				continue
			}
			types <- rtpFrame{b[4], pkt.Timestamp}
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	body, _ := json.Marshal(pc.LocalDescription())
	resp, err := http.Post(hs.URL+"/api/offer", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("offer: %v", err)
	}
	var answer webrtc.SessionDescription
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	if err := pc.SetRemoteDescription(answer); err != nil {
		t.Fatal(err)
	}

	var got []byte
	var ts []uint32
	timeout := time.After(10 * time.Second)
	recv := func(n int) {
		for len(got) < n {
			select {
			case f := <-types:
				got, ts = append(got, f.typ), append(ts, f.ts)
			case <-timeout:
				t.Fatalf("got NAL types %x, want %d frames", got, n)
			}
		}
	}
	recv(3)
	if !bytes.Equal(got, []byte{0x65, 0x41, 0x41}) {
		t.Fatalf("got NAL types %x, want 65 41 41", got)
	}

	// The screen moves again after a second of stillness. Each frame must
	// carry its own capture time: the first one a second after the last,
	// the next one a frame later. Stamped with the previous frame's time,
	// the first looks a second late and the browser buffers for it.
	srv.WriteFrame(encoder.Frame{Data: nal(0x41), PTS: 1066 * time.Millisecond})
	srv.WriteFrame(encoder.Frame{Data: nal(0x41), PTS: 1099 * time.Millisecond})
	recv(5)
	if d := ts[3] - ts[2]; d != 90000 {
		t.Fatalf("after a 1 s pause the RTP clock moved %d ticks, want 90000", d)
	}
	if d := ts[4] - ts[3]; d != 2970 {
		t.Fatalf("33 ms later the RTP clock moved %d ticks, want 2970", d)
	}
}
