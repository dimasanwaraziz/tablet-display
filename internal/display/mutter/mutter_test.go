//go:build linux

package mutter

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
)

// fakeMutter implements the parts of Mutter's ScreenCast and RemoteDesktop
// D-Bus API that the backend uses, on a private bus. It checks that we call
// the API in the order Mutter expects. It does not prove real Mutter
// behaves the same; only a real GNOME session can.
type fakeMutter struct {
	conn *dbus.Conn
	mu   sync.Mutex
	log  []string
	rdID string
}

func (f *fakeMutter) record(s string) {
	f.mu.Lock()
	f.log = append(f.log, s)
	f.mu.Unlock()
}

func (f *fakeMutter) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

const (
	fakeRDSess = dbus.ObjectPath("/org/gnome/Mutter/RemoteDesktop/Session/u1")
	fakeSCSess = dbus.ObjectPath("/org/gnome/Mutter/ScreenCast/Session/u1")
	fakeStream = dbus.ObjectPath("/org/gnome/Mutter/ScreenCast/Stream/u1")
	fakeNodeID = uint32(77)
)

type rdRoot struct{ f *fakeMutter }

func (r rdRoot) CreateSession() (dbus.ObjectPath, *dbus.Error) {
	r.f.record("rd.CreateSession")
	return fakeRDSess, nil
}

type rdSession struct{ f *fakeMutter }

func (r rdSession) Start() *dbus.Error {
	r.f.record("rd.Start")
	go r.f.conn.Emit(fakeStream, scStrmIface+".PipeWireStreamAdded", fakeNodeID)
	return nil
}
func (r rdSession) Stop() *dbus.Error { r.f.record("rd.Stop"); return nil }
func (r rdSession) NotifyTouchDown(stream string, slot uint32, x, y float64) *dbus.Error {
	r.f.record(fmt.Sprintf("touchdown %s %d %.0f %.0f", stream, slot, x, y))
	return nil
}
func (r rdSession) NotifyTouchUp(slot uint32) *dbus.Error {
	r.f.record(fmt.Sprintf("touchup %d", slot))
	return nil
}
func (r rdSession) NotifyPointerMotionAbsolute(stream string, x, y float64) *dbus.Error {
	r.f.record(fmt.Sprintf("motion %s %.0f %.0f", stream, x, y))
	return nil
}
func (r rdSession) NotifyPointerButton(button int32, pressed bool) *dbus.Error {
	r.f.record(fmt.Sprintf("button %d %v", button, pressed))
	return nil
}

type rdProps struct{ f *fakeMutter }

func (p rdProps) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	if iface == rdSessIface && name == "SessionId" {
		return dbus.MakeVariant(p.f.rdID), nil
	}
	return dbus.Variant{}, dbus.MakeFailedError(fmt.Errorf("no property %s.%s", iface, name))
}

type scRoot struct{ f *fakeMutter }

func (s scRoot) CreateSession(props map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	id := ""
	if v, ok := props["remote-desktop-session-id"]; ok {
		id, _ = v.Value().(string)
	}
	s.f.record("sc.CreateSession rd=" + id)
	return fakeSCSess, nil
}

type scSession struct{ f *fakeMutter }

func (s scSession) RecordVirtual(props map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	s.f.record(fmt.Sprintf("sc.RecordVirtual cursor=%v platform=%v", props["cursor-mode"].Value(), props["is-platform"].Value()))
	return fakeStream, nil
}
func (s scSession) Start() *dbus.Error {
	s.f.record("sc.Start")
	go s.f.conn.Emit(fakeStream, scStrmIface+".PipeWireStreamAdded", fakeNodeID)
	return nil
}
func (s scSession) Stop() *dbus.Error { s.f.record("sc.Stop"); return nil }

func startBus(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon not installed")
	}
	cmd := exec.Command("dbus-daemon", "--session", "--nofork", "--print-address")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line)
}

func newFake(t *testing.T, addr string) *fakeMutter {
	t.Helper()
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	f := &fakeMutter{conn: conn, rdID: "rd-session-1"}
	exports := []struct {
		v     any
		path  dbus.ObjectPath
		iface string
	}{
		{rdRoot{f}, rdPath, rdIface},
		{rdSession{f}, fakeRDSess, rdSessIface},
		{rdProps{f}, fakeRDSess, "org.freedesktop.DBus.Properties"},
		{scRoot{f}, scPath, scIface},
		{scSession{f}, fakeSCSess, scSessIface},
	}
	for _, e := range exports {
		if err := conn.Export(e.v, e.path, e.iface); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{scBus, rdBus} {
		if r, err := conn.RequestName(name, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("RequestName %s: %v %v", name, r, err)
		}
	}
	return f
}

func TestMutterFlowWithInput(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr)
	b := &Backend{Connect: func() (*dbus.Conn, error) { return dbus.Connect(addr) }}
	if err := b.Available(); err != nil {
		t.Fatalf("Available: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := b.Open(ctx, display.Options{Width: 1920, Height: 1080, FPS: 30, Cursor: display.CursorEmbedded, EnableInput: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if src := s.GStreamerSource(); !strings.Contains(src, "path=77") {
		t.Fatalf("source %q does not use node 77", src)
	}
	in := s.Input()
	if in == nil {
		t.Fatal("expected input")
	}
	if err := in.TouchDown(0, 100, 200); err != nil {
		t.Fatal(err)
	}
	if err := in.TouchUp(0); err != nil {
		t.Fatal(err)
	}
	if err := in.PointerMove(10, 20); err != nil {
		t.Fatal(err)
	}
	if err := in.PointerButton(display.ButtonRight, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := []string{
		"rd.CreateSession",
		"sc.CreateSession rd=rd-session-1",
		"sc.RecordVirtual cursor=1 platform=true",
		"rd.Start",
		"touchdown " + string(fakeStream) + " 0 100 200",
		"touchup 0",
		"motion " + string(fakeStream) + " 10 20",
		"button 273 true",
		"rd.Stop",
	}
	if got := f.calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMutterFlowViewOnly(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr)
	b := &Backend{Connect: func() (*dbus.Conn, error) { return dbus.Connect(addr) }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := b.Open(ctx, display.Options{Width: 1280, Height: 800, FPS: 60})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if s.Input() != nil {
		t.Fatal("input should be nil when disabled")
	}
	s.Close()
	want := []string{"sc.CreateSession rd=", "sc.RecordVirtual cursor=0 platform=true", "sc.Start", "sc.Stop"}
	if got := f.calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
