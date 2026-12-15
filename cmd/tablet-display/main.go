// Command tablet-display adds a virtual monitor to this computer and shows it
// in any browser on the same network, so a tablet can be used as an extended
// second screen.
//
//	tablet-display -size 2000x1200
//
// Then open the printed URL (or scan the QR code) on the tablet.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"

	"github.com/dimasanwaraziz/tablet-display/internal/display"
	_ "github.com/dimasanwaraziz/tablet-display/internal/display/mutter"
	_ "github.com/dimasanwaraziz/tablet-display/internal/display/testsrc"
	"github.com/dimasanwaraziz/tablet-display/internal/encoder"
	"github.com/dimasanwaraziz/tablet-display/internal/netutil"
	"github.com/dimasanwaraziz/tablet-display/internal/server"
)

// version is set at build time by the release workflow:
// go build -ldflags "-X main.version=v0.1.0"
var version = "dev"

func main() {
	if encoder.IsChild() {
		os.Exit(encoder.ChildMain())
	}
	var (
		port      = flag.Int("port", 8787, "port HTTP (TCP) dan WebRTC (UDP); buka keduanya di firewall")
		portTries = flag.Int("port-tries", 10, "kalau port dipakai, coba port berikutnya sampai sekian kali (1 = jangan pindah)")
		size      = flag.String("size", "1920x1080", "ukuran monitor virtual, LEBARxTINGGI (halaman tablet menyarankan ukuran idealnya)")
		fps       = flag.Int("fps", 30, "frame per detik")
		bitrate   = flag.Int("bitrate", 8000, "batas atas bitrate video dalam kbps (x264: hanya terpakai saat layar ramai)")
		enc       = flag.String("encoder", "x264", "encoder H.264: x264, openh264, va")
		encCustom = flag.String("encoder-pipeline", "", "elemen encoder GStreamer sendiri, menggantikan -encoder (lanjutan)")
		gop       = flag.Int("gop", 0, "jarak keyframe dalam frame (0 = sama dengan -fps, artinya tiap 1 detik)")
		backend   = flag.String("backend", "auto", "backend layar: auto, "+strings.Join(display.Names(), ", "))
		input     = flag.Bool("input", true, "terima sentuhan/mouse dari tablet")
		cursor    = flag.Bool("cursor", true, "tampilkan kursor mouse di tablet")
		curLocal  = flag.Bool("cursor-local", true, "gambar kursor langsung di tablet (bentuknya ikut berubah, geraknya tanpa menunggu video); false = kursor ikut di video")
		token     = flag.String("token", "", "token akses di URL (?k=...); kosong = acak tiap kali jalan")
		noToken   = flag.Bool("no-token", false, "tanpa token: siapa pun di jaringan bisa melihat layar (tidak disarankan)")
		maxView   = flag.Int("max-viewers", 2, "jumlah browser maksimal yang boleh tersambung")
		showQR    = flag.Bool("qr", true, "tampilkan QR code di terminal")
		showVer   = flag.Bool("version", false, "tampilkan versi lalu keluar")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Pakai: %s [opsi]\n\nMenambah monitor virtual dan menayangkannya ke browser di Wi-Fi yang sama.\n\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVer {
		fmt.Println("tablet-display", version)
		return
	}
	log.SetFlags(log.Ltime)
	log.Printf("tablet-display %s", version)

	w, h, err := parseSize(*size)
	if err != nil {
		log.Fatal(err)
	}
	if *gop <= 0 {
		*gop = *fps
	}
	opts := display.Options{Width: w, Height: h, FPS: *fps, EnableInput: *input}
	if *cursor {
		opts.Cursor = display.CursorEmbedded
	}
	if err := opts.Validate(); err != nil {
		log.Fatal(err)
	}
	b, err := display.Get(*backend)
	if err != nil {
		log.Fatal(err)
	}
	if *cursor && *curLocal && b.Name() == "gnome" {
		// The tablet draws the cursor from PipeWire's cursor metadata,
		// which needs the encoder to read PipeWire itself.
		if err := encoder.LocalCursorSupported(); err != nil {
			log.Printf("kursor digambar di video saja (%v)", err)
		} else {
			opts.Cursor = display.CursorMetadata
		}
	}
	encCfg := encoder.Config{Width: w, Height: h, FPS: *fps, BitrateKbps: *bitrate, Encoder: *enc, Custom: *encCustom, GOP: *gop}
	if err := preflight(b.Name(), encCfg, opts.Cursor == display.CursorMetadata); err != nil {
		log.Fatal(err)
	}

	key := *token
	if *noToken {
		key = ""
	} else if key == "" {
		key = randomToken()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("membuat monitor virtual %dx%d lewat backend %q…", w, h, b.Name())
	openCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	sess, err := b.Open(openCtx, opts)
	cancel()
	if err != nil {
		log.Fatalf("gagal membuat monitor virtual: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			log.Printf("menutup sesi: %v", err)
		}
		log.Print("monitor virtual dilepas")
	}()

	srv, ln, usedPort, err := listen(*port, *portTries, server.Config{Token: key, MaxViewers: *maxView, FPS: *fps, Session: sess})
	if err != nil {
		log.Print(err)
		return
	}
	defer srv.Close()
	if usedPort != *port {
		log.Printf("port %d sudah dipakai, pindah ke port %d (buka port ini di firewall kalau perlu)", *port, usedPort)
	}
	httpSrv := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http: %v", err)
			stop()
		}
	}()
	defer httpSrv.Close()

	encCfg.Source = sess.GStreamerSource()
	if pw, ok := sess.(display.PipeWireSession); ok && opts.Cursor == display.CursorMetadata {
		encCfg.PipeWireNode = pw.PipeWireNode()
	}
	encDone := make(chan error, 1)
	go func() { encDone <- runEncoder(ctx, encCfg, srv) }()

	printURLs(usedPort, key, *showQR)
	if b.Name() == "gnome" {
		log.Print("atur posisi monitor baru di Settings > Displays (kiri/kanan dari layar utama)")
	}
	log.Print("tekan Ctrl+C untuk berhenti")

	select {
	case <-ctx.Done():
		log.Print("berhenti…")
	case <-sess.Done():
		log.Print("GNOME menutup sesi monitor virtual")
	case err := <-encDone:
		log.Printf("encoder berhenti: %v", err)
	}
}

// listen opens the TCP listener and the WebRTC UDP port on the same number,
// starting at port. If either is taken it moves on to the next port, up to
// tries ports in total.
func listen(port, tries int, cfg server.Config) (*server.Server, net.Listener, int, error) {
	if tries < 1 {
		tries = 1
	}
	var errs []error
	for p := port; p < port+tries && p <= 65535; p++ {
		ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", p))
		if err != nil {
			errs = append(errs, fmt.Errorf("TCP %d: %w", p, err))
			continue
		}
		cfg.UDPPort = p
		srv, err := server.New(cfg)
		if err != nil {
			ln.Close()
			errs = append(errs, fmt.Errorf("UDP %d: %w", p, err))
			continue
		}
		return srv, ln, p, nil
	}
	return nil, nil, 0, fmt.Errorf("tidak ada port kosong di %d-%d, pakai -port lain:\n%w", port, port+tries-1, errors.Join(errs...))
}

// runEncoder keeps the GStreamer pipeline running, restarting it after a
// crash. It gives up after several quick failures in a row, which usually
// means a missing plugin or a broken pipeline rather than a hiccup.
func runEncoder(ctx context.Context, cfg encoder.Config, srv *server.Server) error {
	enc := encoder.New(cfg)
	enc.OnCursor = srv.SetCursor
	srv.SetEncoder(enc)
	quickFails := 0
	for {
		start := time.Now()
		frames := 0
		err := enc.Run(ctx, func(f encoder.Frame) {
			if frames == 0 {
				log.Printf("encoder: frame pertama diterima (%d byte)", len(f.Data))
			}
			frames++
			srv.WriteFrame(f)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) < 5*time.Second {
			quickFails++
		} else {
			quickFails = 0
		}
		if quickFails >= 4 {
			return err
		}
		log.Printf("encoder berhenti (%v), mulai ulang dalam 2 detik", err)
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func parseSize(s string) (int, int, error) {
	a, b, ok := strings.Cut(strings.ToLower(s), "x")
	w, err1 := strconv.Atoi(a)
	h, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("format -size harus LEBARxTINGGI, misalnya 1920x1080 (dapat %q)", s)
	}
	// H.264 4:2:0 needs even dimensions.
	return w &^ 1, h &^ 1, nil
}

func randomToken() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func printURLs(port int, key string, qr bool) {
	addrs := netutil.LANAddrs()
	q := ""
	if key != "" {
		q = "/?k=" + url.QueryEscape(key)
	}
	if len(addrs) == 0 {
		log.Printf("tidak menemukan IP LAN; coba buka http://<IP-komputer>:%d%s", port, q)
		return
	}
	fmt.Println()
	fmt.Println("Buka di browser tablet (Wi-Fi yang sama):")
	for i, a := range addrs {
		mark := " "
		if i == 0 {
			mark = "*"
		}
		fmt.Printf(" %s http://%s:%d%s   (%s)\n", mark, a.IP, port, q, a.Interface)
	}
	if qr {
		url := fmt.Sprintf("http://%s:%d%s", addrs[0].IP, port, q)
		fmt.Println()
		qrterminal.GenerateWithConfig(url, qrterminal.Config{
			Level: qrterminal.L, Writer: os.Stdout, HalfBlocks: true,
			BlackChar: qrterminal.BLACK_BLACK, WhiteBlackChar: qrterminal.WHITE_BLACK,
			WhiteChar: qrterminal.WHITE_WHITE, BlackWhiteChar: qrterminal.BLACK_WHITE, QuietZone: 1,
		})
	}
	fmt.Println()
}

// preflight checks that gst-launch-1.0 and every element the pipeline needs
// exist, and says which package to install if not.
func preflight(backend string, cfg encoder.Config, localCursor bool) error {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		return errors.New("gst-launch-1.0 tidak ditemukan.\n  Ubuntu/Debian: sudo apt install gstreamer1.0-tools\n  Fedora: sudo dnf install gstreamer1-tools")
	}
	if _, err := exec.LookPath("gst-inspect-1.0"); err != nil {
		return nil // can't check; the pipeline will say what's missing
	}
	need, err := cfg.Elements()
	if err != nil {
		return err
	}
	switch backend {
	case "gnome":
		if localCursor {
			need = append(need, "appsrc") // video comes from our own PipeWire reader
		} else {
			need = append(need, "pipewiresrc")
		}
	case "test":
		need = append(need, "videotestsrc", "timeoverlay")
	}
	var missing []string
	for _, el := range need {
		if exec.Command("gst-inspect-1.0", "--exists", el).Run() != nil {
			missing = append(missing, el)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "elemen GStreamer belum terpasang: %s\n", strings.Join(missing, ", "))
	for _, el := range missing {
		if hint, ok := packageHints[el]; ok {
			fmt.Fprintf(&sb, "  %-12s %s\n", el+":", hint)
		}
	}
	return errors.New(strings.TrimRight(sb.String(), "\n"))
}

var packageHints = map[string]string{
	"pipewiresrc":  "Ubuntu: gstreamer1.0-pipewire | Fedora: pipewire-gstreamer",
	"videoconvert": "Ubuntu: gstreamer1.0-plugins-base | Fedora: gstreamer1-plugins-base",
	"videorate":    "Ubuntu: gstreamer1.0-plugins-base | Fedora: gstreamer1-plugins-base",
	"videotestsrc": "Ubuntu: gstreamer1.0-plugins-base | Fedora: gstreamer1-plugins-base",
	"timeoverlay":  "Ubuntu: gstreamer1.0-plugins-base | Fedora: gstreamer1-plugins-base",
	"appsrc":       "Ubuntu: gstreamer1.0-plugins-base | Fedora: gstreamer1-plugins-base",
	"fdsink":       "Ubuntu: gstreamer1.0-tools / libgstreamer1.0-0 | Fedora: gstreamer1",
	"h264parse":    "Ubuntu: gstreamer1.0-plugins-bad | Fedora: gstreamer1-plugins-bad-free",
	"gdppay":       "Ubuntu: gstreamer1.0-plugins-bad | Fedora: gstreamer1-plugins-bad-free",
	"x264enc":      "Ubuntu: gstreamer1.0-plugins-ugly | Fedora: gstreamer1-plugins-ugly (RPM Fusion); atau pakai -encoder openh264",
	"openh264enc":  "Ubuntu: gstreamer1.0-plugins-bad | Fedora: gstreamer1-plugin-openh264",
	"vah264enc":    "Ubuntu: gstreamer1.0-plugins-bad + intel-media-va-driver-non-free (Intel) atau mesa-va-drivers (AMD); cek dengan vainfo, lalu rm -rf ~/.cache/gstreamer-1.0 | Fedora: gstreamer1-plugins-bad-free + intel-media-driver / mesa-va-drivers",
	"vapostproc":   "Ubuntu: gstreamer1.0-plugins-bad + intel-media-va-driver-non-free (Intel) atau mesa-va-drivers (AMD); cek dengan vainfo, lalu rm -rf ~/.cache/gstreamer-1.0 | Fedora: gstreamer1-plugins-bad-free + intel-media-driver / mesa-va-drivers",
}
