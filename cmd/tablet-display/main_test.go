package main

import (
	"net"
	"testing"

	"github.com/dimasanwaraziz/tablet-display/internal/server"
)

func TestListenMovesToNextFreePort(t *testing.T) {
	// Take TCP 18900 and UDP 18901, so the first fully free port is 18902.
	tcp, err := net.Listen("tcp4", ":18900")
	if err != nil {
		t.Skip("port 18900 not available in this environment")
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", ":18901")
	if err != nil {
		t.Skip("port 18901 not available in this environment")
	}
	defer udp.Close()

	srv, ln, port, err := listen(18900, 5, server.Config{FPS: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer srv.Close()
	if port != 18902 {
		t.Fatalf("port = %d, want 18902", port)
	}

	if _, _, _, err := listen(18900, 1, server.Config{FPS: 30}); err == nil {
		t.Fatal("expected an error when the only allowed port is taken")
	}
}
