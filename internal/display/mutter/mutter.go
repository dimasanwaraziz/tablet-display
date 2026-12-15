//go:build linux

// Package mutter creates a virtual monitor on GNOME (Wayland) using Mutter's
// own D-Bus APIs:
//
//   - org.gnome.Mutter.ScreenCast: Session.RecordVirtual adds a new monitor
//     to the desktop and streams it over PipeWire. Its size is whatever the
//     PipeWire consumer (our GStreamer pipeline) asks for in its caps.
//   - org.gnome.Mutter.RemoteDesktop: lets us inject pointer and touch
//     events into that monitor.
//
// These are the same APIs gnome-remote-desktop and xdg-desktop-portal-gnome
// use. They are not a stable public API, so behaviour can change between
// GNOME releases. No permission dialog is shown because we talk to Mutter
// directly instead of through the portal; GNOME still shows its
// "screen is being shared" indicator in the top bar.
package mutter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
)

const (
	scBus       = "org.gnome.Mutter.ScreenCast"
	scPath      = "/org/gnome/Mutter/ScreenCast"
	scIface     = "org.gnome.Mutter.ScreenCast"
	scSessIface = "org.gnome.Mutter.ScreenCast.Session"
	scStrmIface = "org.gnome.Mutter.ScreenCast.Stream"

	rdBus       = "org.gnome.Mutter.RemoteDesktop"
	rdPath      = "/org/gnome/Mutter/RemoteDesktop"
	rdIface     = "org.gnome.Mutter.RemoteDesktop"
	rdSessIface = "org.gnome.Mutter.RemoteDesktop.Session"

	// evdev button codes (linux/input-event-codes.h)
	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112
)

// Backend is the GNOME/Mutter backend.
type Backend struct {
	// Connect opens the session bus. Tests replace it to talk to a fake Mutter.
	Connect func() (*dbus.Conn, error)
}

func init() {
	display.Register(&Backend{}, 10)
}

func (b *Backend) Name() string { return "gnome" }

func (b *Backend) connect() (*dbus.Conn, error) {
	if b.Connect != nil {
		return b.Connect()
	}
	// A private connection: when it closes, Mutter tears the sessions down
	// and the virtual monitor disappears, even if we crash.
	return dbus.ConnectSessionBus()
}

func (b *Backend) Available() error {
	if b.Connect == nil {
		if t := os.Getenv("XDG_SESSION_TYPE"); t != "" && t != "wayland" {
			return fmt.Errorf("sesi ini %q, backend gnome butuh Wayland", t)
		}
	}
	conn, err := b.connect()
	if err != nil {
		return fmt.Errorf("tidak bisa membuka session D-Bus: %w", err)
	}
	defer conn.Close()
	var has bool
	if err := conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, scBus).Store(&has); err != nil {
		return err
	}
	if !has {
		return errors.New("org.gnome.Mutter.ScreenCast tidak ada di session bus (bukan GNOME?)")
	}
	return nil
}

type session struct {
	conn       *dbus.Conn
	scSession  dbus.BusObject
	rdSession  dbus.BusObject // nil when input is disabled
	streamPath dbus.ObjectPath
	node       uint32
	w, h, fps  int
	done       chan struct{}
	closeOnce  sync.Once
	signals    chan *dbus.Signal
}

func (b *Backend) Open(ctx context.Context, opts display.Options) (display.Session, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	conn, err := b.connect()
	if err != nil {
		return nil, fmt.Errorf("session D-Bus: %w", err)
	}
	s := &session{conn: conn, w: opts.Width, h: opts.Height, fps: opts.FPS, done: make(chan struct{})}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()

	s.signals = make(chan *dbus.Signal, 16)
	conn.Signal(s.signals)

	scProps := map[string]dbus.Variant{}
	if opts.EnableInput {
		var rdSessPath dbus.ObjectPath
		if err := conn.Object(rdBus, rdPath).CallWithContext(ctx, rdIface+".CreateSession", 0).Store(&rdSessPath); err != nil {
			return nil, fmt.Errorf("RemoteDesktop.CreateSession: %w", err)
		}
		s.rdSession = conn.Object(rdBus, rdSessPath)
		v, err := s.rdSession.GetProperty(rdSessIface + ".SessionId")
		if err != nil {
			return nil, fmt.Errorf("RemoteDesktop SessionId: %w", err)
		}
		id, _ := v.Value().(string)
		if id == "" {
			return nil, fmt.Errorf("RemoteDesktop SessionId kosong: %v", v)
		}
		scProps["remote-desktop-session-id"] = dbus.MakeVariant(id)
		if err := s.watch(rdSessPath, rdSessIface, "Closed"); err != nil {
			return nil, err
		}
	}

	var scSessPath dbus.ObjectPath
	if err := conn.Object(scBus, scPath).CallWithContext(ctx, scIface+".CreateSession", 0, scProps).Store(&scSessPath); err != nil {
		return nil, fmt.Errorf("ScreenCast.CreateSession: %w", err)
	}
	s.scSession = conn.Object(scBus, scSessPath)
	if err := s.watch(scSessPath, scSessIface, "Closed"); err != nil {
		return nil, err
	}

	cursor := uint32(0) // hidden
	switch opts.Cursor {
	case display.CursorEmbedded:
		cursor = 1
	case display.CursorMetadata:
		cursor = 2
	}
	recProps := map[string]dbus.Variant{
		"cursor-mode": dbus.MakeVariant(cursor),
		// is-platform: treat it like a real monitor (shows up in Settings >
		// Displays, windows can be moved onto it, it can be arranged).
		"is-platform": dbus.MakeVariant(true),
	}
	if err := s.scSession.CallWithContext(ctx, scSessIface+".RecordVirtual", 0, recProps).Store(&s.streamPath); err != nil {
		return nil, fmt.Errorf("ScreenCast.Session.RecordVirtual: %w (GNOME terlalu lama? butuh GNOME 40+)", err)
	}
	// Subscribe before Start, otherwise we can miss the signal.
	if err := s.watch(s.streamPath, scStrmIface, "PipeWireStreamAdded"); err != nil {
		return nil, err
	}

	// When linked to a remote desktop session, Mutter starts the screen
	// cast together with the remote desktop session.
	if s.rdSession != nil {
		err = s.rdSession.CallWithContext(ctx, rdSessIface+".Start", 0).Err
	} else {
		err = s.scSession.CallWithContext(ctx, scSessIface+".Start", 0).Err
	}
	if err != nil {
		return nil, fmt.Errorf("Session.Start: %w", err)
	}

	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for s.node == 0 {
		select {
		case sig, open := <-s.signals:
			if !open {
				return nil, errors.New("koneksi D-Bus tertutup sebelum stream siap")
			}
			switch {
			case sig.Path == s.streamPath && sig.Name == scStrmIface+".PipeWireStreamAdded":
				if len(sig.Body) == 1 {
					s.node, _ = sig.Body[0].(uint32)
				}
				if s.node == 0 {
					return nil, fmt.Errorf("PipeWireStreamAdded tanpa node id: %v", sig.Body)
				}
			case strings.HasSuffix(sig.Name, ".Closed"):
				return nil, errors.New("Mutter menutup sesi sebelum stream siap")
			}
		case <-timeout.C:
			return nil, errors.New("tidak ada PipeWireStreamAdded dari Mutter dalam 10 detik")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	go s.loop()
	ok = true
	return s, nil
}

func (s *session) watch(path dbus.ObjectPath, iface, member string) error {
	return s.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(path),
		dbus.WithMatchInterface(iface),
		dbus.WithMatchMember(member),
	)
}

// loop waits for Mutter to close the session on its own.
func (s *session) loop() {
	for sig := range s.signals {
		if strings.HasSuffix(sig.Name, ".Closed") {
			s.closeOnce.Do(func() { close(s.done) })
			return
		}
	}
	s.closeOnce.Do(func() { close(s.done) })
}

func (s *session) GStreamerSource() string {
	// The virtual monitor takes the size and the maximum frame rate we ask
	// for in the caps right after this source. Mutter only sends a frame
	// when something on the monitor changed, so an idle desktop costs
	// almost nothing to encode. keepalive-time re-sends the last frame once
	// a second while idle, which keeps the stream and the stats alive.
	return fmt.Sprintf("pipewiresrc path=%d do-timestamp=true always-copy=true keepalive-time=1000", s.node)
}

// PipeWireNode is the stream's node, for reading it without GStreamer.
func (s *session) PipeWireNode() uint32 { return s.node }

func (s *session) Size() (int, int) { return s.w, s.h }

func (s *session) Done() <-chan struct{} { return s.done }

func (s *session) Input() display.Input {
	if s.rdSession == nil {
		return nil
	}
	return (*input)(s)
}

func (s *session) Close() error {
	var errs []error
	if s.rdSession != nil {
		if err := s.rdSession.Call(rdSessIface+".Stop", 0).Err; err != nil {
			errs = append(errs, err)
		}
	} else if s.scSession != nil {
		if err := s.scSession.Call(scSessIface+".Stop", 0).Err; err != nil {
			errs = append(errs, err)
		}
	}
	s.closeOnce.Do(func() { close(s.done) })
	if err := s.conn.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// input implements display.Input on top of the RemoteDesktop session.
type input session

func (in *input) call(method string, args ...any) error {
	return in.rdSession.Call(rdSessIface+"."+method, 0, args...).Err
}

func (in *input) PointerMove(x, y float64) error {
	return in.call("NotifyPointerMotionAbsolute", string(in.streamPath), x, y)
}

func (in *input) PointerButton(b display.Button, pressed bool) error {
	code := int32(btnLeft)
	switch b {
	case display.ButtonRight:
		code = btnRight
	case display.ButtonMiddle:
		code = btnMiddle
	}
	return in.call("NotifyPointerButton", code, pressed)
}

func (in *input) Scroll(dx, dy int) error {
	// axis 0 = vertical, 1 = horizontal
	if dy != 0 {
		if err := in.call("NotifyPointerAxisDiscrete", uint32(0), int32(dy)); err != nil {
			return err
		}
	}
	if dx != 0 {
		return in.call("NotifyPointerAxisDiscrete", uint32(1), int32(dx))
	}
	return nil
}

func (in *input) TouchDown(slot uint32, x, y float64) error {
	return in.call("NotifyTouchDown", string(in.streamPath), slot, x, y)
}

func (in *input) TouchMove(slot uint32, x, y float64) error {
	return in.call("NotifyTouchMotion", string(in.streamPath), slot, x, y)
}

func (in *input) TouchUp(slot uint32) error {
	return in.call("NotifyTouchUp", slot)
}
