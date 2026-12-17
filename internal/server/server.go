// Package server serves the tablet web page and streams encoded frames to
// every connected browser over WebRTC. Input from the browser comes back
// over a WebRTC data channel and is injected into the virtual display.
package server

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
	"github.com/dimasanwaraziz/tablet-display/internal/netutil"
)

//go:embed web
var webFS embed.FS

// h264Codec is constrained baseline, packetization-mode 1: the profile every
// browser (Chrome, Safari, Firefox) can decode in WebRTC.
var h264Codec = webrtc.RTPCodecCapability{
	MimeType:    webrtc.MimeTypeH264,
	ClockRate:   90000,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
}

// Config for the server.
type Config struct {
	Token      string // required in ?k= for API calls; empty disables the check
	UDPPort    int    // single UDP port for all WebRTC media
	MaxViewers int
	FPS        int
	Session    display.Session
}

// Server is an http.Handler plus a frame sink.
type Server struct {
	cfg   Config
	api   *webrtc.API
	mux   *http.ServeMux
	touch *slotAllocator

	mu      sync.Mutex
	viewers map[*viewer]struct{}
	lastPTS time.Duration
	stats   encStats
	rate    rateControl
	cursor  cursorState
	// gop holds every frame since the last keyframe. Frames only come when
	// the screen changes, so the next keyframe can be far away; a new
	// viewer gets this burst at once and shows the current picture.
	gop []encoder.Frame

	udpMux    ice.UDPMux
	done      chan struct{}
	closeOnce sync.Once
}

type viewer struct {
	pc        *webrtc.PeerConnection
	track     *webrtc.TrackLocalStaticSample
	writeMu   sync.Mutex // keeps frames in order: catch-up burst, then live
	started   bool       // got a keyframe already; guarded by writeMu
	remote    string
	touches   map[int]uint32      // browser pointerId -> touch slot
	dc        *webrtc.DataChannel // ordered and reliable: clicks, touches, cursor pictures
	fast      *webrtc.DataChannel // unordered, no retransmits: mouse moves, cursor positions
	mu        sync.Mutex
	link      linkStats   // network quality from RTCP reports
	in        inputTiming // guarded by mu
	inq       []inputMsg  // input not yet given to GNOME; guarded by mu
	injecting bool        // drainInput is running; guarded by mu
	gone      bool        // removed: drop queued input; guarded by mu
}

// New creates the server and opens the WebRTC UDP port.
func New(cfg Config) (*Server, error) {
	if cfg.MaxViewers <= 0 {
		cfg.MaxViewers = 4
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: h264Codec, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	// NACK (retransmit lost packets over Wi-Fi) + RTCP reports.
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	udpMux, err := ice.NewMultiUDPMuxFromPort(cfg.UDPPort,
		ice.UDPMuxFromPortWithInterfaceFilter(func(name string) bool { return !netutil.IsVirtual(name) }))
	if err != nil {
		return nil, fmt.Errorf("tidak bisa membuka UDP port %d: %w", cfg.UDPPort, err)
	}
	se.SetICEUDPMux(udpMux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetInterfaceFilter(func(name string) bool { return !netutil.IsVirtual(name) })

	s := &Server{
		cfg:     cfg,
		api:     webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se)),
		mux:     http.NewServeMux(),
		touch:   newSlotAllocator(),
		viewers: map[*viewer]struct{}{},
		udpMux:  udpMux,
		done:    make(chan struct{}),
	}
	go s.statsLoop()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServerFS(static)
	s.mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The page changes with each version; make the tablet check.
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}))
	s.mux.HandleFunc("GET /api/info", s.auth(s.handleInfo))
	s.mux.HandleFunc("POST /api/offer", s.auth(s.handleOffer))
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(s.cfg.Token)) != 1 {
			http.Error(w, "token salah: buka URL lengkap yang ditampilkan di terminal (dengan ?k=...)", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	wd, ht := s.cfg.Session.Size()
	writeJSON(w, map[string]any{"width": wd, "height": ht, "fps": s.cfg.FPS, "input": s.cfg.Session.Input() != nil})
}

func (s *Server) handleOffer(w http.ResponseWriter, r *http.Request) {
	var offer webrtc.SessionDescription
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&offer); err != nil || offer.Type != webrtc.SDPTypeOffer {
		http.Error(w, "offer SDP tidak valid", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	full := len(s.viewers) >= s.cfg.MaxViewers
	s.mu.Unlock()
	if full {
		http.Error(w, "terlalu banyak viewer", http.StatusServiceUnavailable)
		return
	}
	answer, err := s.addViewer(offer, r.RemoteAddr)
	if err != nil {
		log.Printf("viewer %s: %v", r.RemoteAddr, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, answer)
}

func (s *Server) addViewer(offer webrtc.SessionDescription, remote string) (*webrtc.SessionDescription, error) {
	pc, err := s.api.NewPeerConnection(webrtc.Configuration{}) // LAN only: no STUN/TURN
	if err != nil {
		return nil, err
	}
	track, err := webrtc.NewTrackLocalStaticSample(h264Codec, "video", "tablet-display")
	if err != nil {
		pc.Close()
		return nil, err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		pc.Close()
		return nil, err
	}
	v := &viewer{pc: pc, track: track, remote: remote, touches: map[int]uint32{}}
	// RTCP must be read so interceptors (NACK etc.) work; it also carries
	// loss, rtt and keyframe requests for rate control.
	go s.readRTCP(v, func() ([]rtcp.Packet, error) {
		pkts, _, err := sender.ReadRTCP()
		return pkts, err
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		switch dc.Label() {
		case "input":
			v.mu.Lock()
			v.dc = dc
			v.mu.Unlock()
			dc.OnOpen(func() { s.sendCursor(v) })
		case "fast":
			// A late position is worse than a lost one: no waiting for
			// retransmits or for older messages.
			v.mu.Lock()
			v.fast = dc
			v.mu.Unlock()
		default:
			return
		}
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { s.handleInput(v, msg.Data) })
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		log.Printf("viewer %s: %s", remote, st)
		switch st {
		case webrtc.PeerConnectionStateConnected:
			n, sent := s.startViewer(v)
			log.Printf("viewer %s tersambung (%d viewer aktif, %d frame awal dikirim)", remote, n, sent)
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			s.removeViewer(v)
		}
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		pc.Close()
		return nil, fmt.Errorf("SetRemoteDescription: %w", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("CreateAnswer (browser tidak menawarkan H.264?): %w", err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		pc.Close()
		return nil, err
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
		pc.Close()
		return nil, errors.New("ICE gathering timeout")
	}
	return pc.LocalDescription(), nil
}

func (s *Server) removeViewer(v *viewer) {
	s.mu.Lock()
	_, ok := s.viewers[v]
	delete(s.viewers, v)
	n := len(s.viewers)
	s.mu.Unlock()
	go v.pc.Close()
	if !ok {
		return
	}
	// Lift any fingers still down, otherwise GNOME thinks they're pressed.
	v.mu.Lock()
	v.gone = true
	for id, slot := range v.touches {
		if in := s.cfg.Session.Input(); in != nil {
			_ = in.TouchUp(slot)
		}
		s.touch.release(slot)
		delete(v.touches, id)
	}
	v.mu.Unlock()
	log.Printf("viewer %s putus (%d viewer aktif)", v.remote, n)
}

// maxGOP caps the catch-up cache. With the GOP length the encoder is given
// it never gets this long; it only guards against a custom encoder that
// sends no keyframes.
const maxGOP = 600

// startViewer registers a connected viewer and sends it the frames since
// the last keyframe, so the picture shows at once even on an idle screen.
func (s *Server) startViewer(v *viewer) (viewers, sent int) {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	// Taking the cache and joining the viewer list in one step means every
	// frame is sent exactly once: either in the burst or live afterwards.
	s.mu.Lock()
	gop := append([]encoder.Frame(nil), s.gop...)
	s.viewers[v] = struct{}{}
	viewers = len(s.viewers)
	s.mu.Unlock()
	if len(gop) == 0 || !gop[0].Keyframe {
		return viewers, 0 // starts at the next keyframe instead
	}
	for _, f := range gop {
		// A tiny duration so the browser shows the burst right away.
		v.write(f, time.Millisecond)
	}
	v.started = true
	return viewers, len(gop)
}

// WriteFrame sends one encoded access unit to every viewer. Viewers that
// joined with nothing cached start at the next keyframe.
func (s *Server) WriteFrame(f encoder.Frame) {
	dur := time.Second / time.Duration(s.cfg.FPS)
	s.mu.Lock()
	if f.PTS >= 0 && s.lastPTS > 0 {
		// Frames come only when the screen changes, so gaps can be long.
		if d := f.PTS - s.lastPTS; d > 0 && d < 10*time.Second {
			dur = d
		}
	}
	if f.PTS >= 0 {
		s.lastPTS = f.PTS
	}
	s.stats.add(time.Now(), f)
	switch {
	case f.Keyframe:
		s.gop = append(s.gop[:0], f)
	case len(s.gop) > 0 && len(s.gop) < maxGOP:
		s.gop = append(s.gop, f)
	default:
		s.gop = s.gop[:0]
	}
	vs := make([]*viewer, 0, len(s.viewers))
	for v := range s.viewers {
		vs = append(vs, v)
	}
	s.mu.Unlock()

	for _, v := range vs {
		v.writeMu.Lock()
		if !v.started && f.Keyframe {
			v.started = true
		}
		if v.started {
			v.write(f, dur)
		}
		v.writeMu.Unlock()
	}
}

// write sends f, dur after the previous frame. pion stamps a sample with
// the RTP clock as it stands and only then adds its Duration, so the clock
// is moved first by an empty sample (which sends nothing). Otherwise every
// frame carries the previous frame's time: after a still screen the first
// moving frame looks a whole pause late and the browser's jitter buffer
// grows to hundreds of ms.
func (v *viewer) write(f encoder.Frame, dur time.Duration) {
	_ = v.track.WriteSample(media.Sample{Duration: dur})
	if err := v.track.WriteSample(media.Sample{Data: f.Data}); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		log.Printf("viewer %s: kirim frame: %v", v.remote, err)
	}
}

// Viewers returns the number of connected viewers.
func (s *Server) Viewers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.viewers)
}

// Close disconnects every viewer.
func (s *Server) Close() {
	first := false
	s.closeOnce.Do(func() { close(s.done); first = true })
	s.mu.Lock()
	vs := make([]*viewer, 0, len(s.viewers))
	for v := range s.viewers {
		vs = append(vs, v)
	}
	s.mu.Unlock()
	for _, v := range vs {
		s.removeViewer(v)
	}
	if first {
		_ = s.udpMux.Close() // frees the UDP port
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
