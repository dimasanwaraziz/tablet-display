# tablet-display

Jadikan tablet sebagai **monitor kedua (extend)** untuk komputer Linux, cukup lewat browser di Wi-Fi yang sama. Tidak perlu install aplikasi apa pun di tablet.

```
komputer (GNOME Wayland)                                  tablet
┌──────────────────────────────────────────┐            ┌──────────────┐
│ Mutter: monitor virtual baru (RecordVirtual)          │   browser    │
│   └─ PipeWire ─► GStreamer (H.264) ─► Go server ──────►  <video>     │
│                                        (WebRTC, LAN)  │              │
│ Mutter RemoteDesktop ◄── sentuhan/mouse ◄─ data channel ◄─ sentuhan  │
└──────────────────────────────────────────┘            └──────────────┘
```

> **Status: prototipe.** Bagian streaming (GStreamer → WebRTC → klien) sudah diuji otomatis.
> Bagian yang menyentuh GNOME sungguhan **belum pernah dijalankan di desktop GNOME asli**,
> lihat [Apa yang sudah dan belum diuji](#apa-yang-sudah-dan-belum-diuji).

## Kebutuhan

- Linux dengan **GNOME di Wayland** (GNOME 40 ke atas; Ubuntu 22.04+, Fedora 34+). Cek: `echo $XDG_SESSION_TYPE` harus `wayland`.
- GStreamer + plugin PipeWire (binary ini memuat library GStreamer dan memakai `gst-launch-1.0` sebagai cadangan, jadi GStreamer harus terpasang):

  Ubuntu/Debian:
  ```bash
  sudo apt install gstreamer1.0-tools gstreamer1.0-pipewire \
    gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad gstreamer1.0-plugins-ugly
  ```
  Fedora:
  ```bash
  sudo dnf install gstreamer1-tools pipewire-gstreamer gstreamer1-plugins-base \
    gstreamer1-plugins-good gstreamer1-plugins-bad-free gstreamer1-plugin-openh264
  # x264enc ada di RPM Fusion (gstreamer1-plugins-ugly); tanpa itu pakai -encoder openh264
  ```
- Tablet dan komputer di jaringan yang sama, dan tablet bisa menjangkau komputer (beberapa Wi-Fi kantor/tamu memblokir antar-perangkat, lihat troubleshooting).
- Browser tablet: Chrome/Edge di Android, Safari di iPad. Semuanya harus bisa decode H.264.

> **Komputer kantor:** cek dulu aturan kantor soal memasang aplikasi, membuka port, dan menayangkan layar ke perangkat pribadi. Aplikasi ini membuka port di jaringan lokal dan menampilkan isi layar ke siapa pun yang punya URL-nya (termasuk tokennya).

## Install dari Releases

Setiap tag versi (`v0.1.0`, dst.) otomatis dibuild oleh GitHub Actions jadi binary Linux `amd64` dan `arm64`.

```bash
# ganti versi sesuai yang ada di halaman Releases
VER=v0.1.0
curl -LO https://github.com/dimasanwaraziz/tablet-display/releases/download/$VER/tablet-display_${VER}_linux_amd64.tar.gz
tar xzf tablet-display_${VER}_linux_amd64.tar.gz
cd tablet-display_${VER}_linux_amd64
./tablet-display -version
```

Kalau repo-nya private, `curl` di atas butuh login. Pakai `gh release download $VER -R dimasanwaraziz/tablet-display` atau download dari halaman Releases di browser.

Membuat rilis baru:

```bash
git tag v0.1.0
git push origin v0.1.0
```

## Build sendiri

Butuh Go 1.24+.

```bash
CGO_ENABLED=0 go build -o tablet-display ./cmd/tablet-display
```

## Cara pakai

**1. Uji jaringan dulu dengan pola uji** (tidak menyentuh desktop sama sekali):

```bash
./tablet-display -backend test
```

Buka URL yang muncul (atau scan QR) di tablet. Kalau bola yang bergerak dan jam muncul, berarti jaringan, firewall, dan browser tablet beres. Sentuhan di tablet muncul sebagai log `test input: ...` di terminal.

**2. Jalankan monitor virtual sungguhan:**

```bash
./tablet-display -size 2000x1200
```

- Halaman tablet menampilkan ukuran idealnya (misalnya `-size 2560x1600`). Pakai ukuran itu supaya tajam, atau lebih kecil supaya lebih ringan.
- Monitor baru muncul di **Settings > Displays**. Atur posisinya (kiri/kanan) dan skalanya di sana.
- Tekan **Layar penuh** di tablet. Ketuk pojok kanan atas 3x untuk memunculkan panel lagi.
- Ctrl+C di terminal menghapus monitor virtual; jendela yang ada di sana pindah kembali ke layar utama.

**Firewall** (kalau aktif). Port yang sama dipakai untuk TCP (halaman web) dan UDP (video):

```bash
sudo ufw allow 8787/tcp
sudo ufw allow 8787/udp
# atau sekaligus semua port cadangan:
# sudo ufw allow 8787:8796/tcp
# sudo ufw allow 8787:8796/udp
```

### Opsi

| Opsi | Default | Arti |
|---|---|---|
| `-size` | `1920x1080` | ukuran monitor virtual |
| `-fps` | `30` | frame per detik (60 lebih halus, lebih berat) |
| `-bitrate` | `8000` | batas atas dalam kbps; naikkan kalau buram saat bergerak, turunkan kalau patah-patah |
| `-encoder` | `x264` | `x264` (software), `openh264` (software), `va` (GPU Intel/AMD via VA-API) |
| `-encoder-pipeline` | | elemen GStreamer sendiri, mis. `"nvh264enc bitrate=8000"` (lanjutan) |
| `-gop` | = fps | jarak keyframe; viewer baru menunggu sampai keyframe berikutnya |
| `-input` | `true` | terima sentuhan/mouse dari tablet; `-input=false` untuk tampilan saja |
| `-cursor` | `true` | tampilkan kursor mouse PC di tablet |
| `-cursor-local` | `true` | kursor digambar langsung oleh halaman tablet (bentuknya ikut berubah, geraknya tidak menunggu video); `false` = kursor ikut di dalam video seperti versi lama |
| `-port` | `8787` | port TCP + UDP |
| `-port-tries` | `10` | kalau port dipakai, coba port berikutnya (8787, 8788, ... 8796). `1` = jangan pindah |
| `-token` | acak | token di URL (`?k=...`); acak tiap kali jalan kecuali diisi |
| `-no-token` | `false` | matikan token (siapa pun di jaringan bisa melihat dan mengontrol) |
| `-max-viewers` | `2` | jumlah browser maksimal |
| `-backend` | `auto` | `gnome` atau `test` |

## Delay, fps, dan resolusi

- **Resolusi:** `-size LEBARxTINGGI`, misalnya `-size 1280x800`. Halaman di tablet menampilkan ukuran yang pas untuk layarnya. Skala diatur di Settings > Displays.
- **FPS:** `-fps 60` (default 30, maksimal 120). Lebih mulus, tapi PC meng-encode dua kali lebih banyak.
- **Delay:** lewat Wi-Fi tidak bisa nol. Yang paling membantu: `-size` sesuai tablet, `-encoder va` (encode di GPU Intel/AMD), `-bitrate` lebih kecil, dan Wi-Fi 5 GHz.
- **Hanya saat layar berubah:** seperti Chrome Remote Desktop, frame hanya di-encode kalau ada yang berubah di monitor virtual (plus satu frame per detik saat diam). Layar diam hampir tidak memakai CPU. Tablet yang baru tersambung langsung menerima frame sejak keyframe terakhir, jadi gambarnya muncul walau layar sedang diam.
- **Tajam lagi saat diam (x264):** encoder menjaga kualitas tetap dan memakai `-bitrate` hanya sebagai batas atas. Satu frame paling banyak berisi sekitar 100 ms dari `-bitrate`, supaya frame besar (keyframe) tidak menyumbat Wi-Fi. Saat layar ramai bergerak, gambar bisa sedikit buram supaya tidak melewati batas; begitu diam, frame berikutnya menajamkannya lagi dalam sekitar satu detik. Layar sederhana atau diam memakai bitrate jauh di bawah batas. `-encoder va` dan `openh264` memakai bitrate tetap sebagai targetnya.
- **Bitrate otomatis:** tablet melaporkan paket yang hilang dan waktu bolak-balik (rtt) sekitar sekali per detik. Kalau lebih dari 4% paket hilang atau rtt naik lebih dari 60 ms dari biasanya, batas bitrate turun 30% (paling rendah 1/8 dari `-bitrate`, minimal 300 kbps), jadi gambar sedikit buram sebentar tapi tidak tertinggal. Begitu Wi-Fi lega, batasnya naik lagi 15% per detik sampai `-bitrate`. Terminal mencatat setiap penurunan, dan statistik di tablet menampilkan batas yang sedang dipakai.
- **Pulih cepat:** kalau tablet kehilangan gambar (paket hilang yang tidak terkirim ulang), PC langsung mengirim keyframe baru, paling sering sekali per detik.
- **Kursor terpisah dari video:** seperti Chrome Remote Desktop, kursor PC tidak ikut di-encode. Aplikasi membaca layar langsung dari PipeWire beserta posisi dan gambar kursornya, lalu halaman tablet menggambar kursor itu di atas video. Bentuknya ikut berubah (panah, tangan, garis teks, panah resize), geraknya tidak menunggu frame video, dan menggerakkan mouse tidak membuat seluruh layar di-encode ulang. Kalau tablet dipakai dengan mouse, kursor langsung mengikuti mouse tablet. Posisi kursor dan gerakan mouse lewat jalur data yang tidak menunggu paket hilang dikirim ulang, karena posisi baru selalu menggantikan yang lama. Kalau library PipeWire tidak bisa dimuat, kursor kembali digambar di video. `-cursor-local=false` memaksa cara lama.
- **Sentuhan tidak menumpuk:** gerakan jari, pena, dan mouse dikirim paling banyak satu per frame layar tablet, dan ditahan selama Wi-Fi belum selesai mengirim yang sebelumnya; begitu lancar, hanya posisi terbaru yang dikirim. Di PC, gerakan yang belum diambil GNOME diganti yang terbaru. Sentuh, lepas, klik, dan scroll tidak pernah dibuang dan tetap berurutan. Dulu setiap gerakan masuk antrean, jadi setelah Wi-Fi tersendat PC memutar ulang gerakan lama dan makin lama makin tertinggal.
- **Buffer video dipulihkan otomatis:** tablet memantau buffer video browser. Kalau buffer yang dituju browser tetap di atas 150 ms selama 5 detik, tablet menyambung ulang sendiri (paling sering sekali per menit) supaya buffer kosong lagi. Gambar hilang sekitar 1 detik lalu langsung muncul karena PC mengirim gambar terakhir.
- **Cara kerjanya:** encoder berjalan sebagai proses anak dari binary yang sama dan memuat library GStreamer langsung, supaya bitrate bisa diubah dan keyframe bisa diminta saat berjalan. Kalau library itu tidak bisa dimuat, aplikasi kembali memakai `gst-launch-1.0` tanpa bitrate otomatis.
- **Beban PC:** konversi warna (BGRx ke YUV) memakai semua core CPU; di tes 2800x1840 dengan 4 core turun dari sekitar 10 ms ke 4 ms per frame. Dengan `-encoder va`, konversi dan encode sama-sama di GPU (`vapostproc` + `vah264enc`).
- **Memasang encoder GPU (Ubuntu):** `sudo apt install vainfo gstreamer1.0-plugins-bad` plus `intel-media-va-driver-non-free` (Intel) atau `mesa-va-drivers` (AMD). Cek `vainfo | grep -i h264` harus ada `VAEntrypointEncSlice` atau `EncSliceLP`, lalu `rm -rf ~/.cache/gstreamer-1.0` dan `gst-inspect-1.0 vah264enc`.

**Statistik (untuk debug).** Buka panel (ketuk pojok kanan atas 3x), tekan **Statistik**. Angka muncul di pojok kiri atas; tekan **Sembunyikan statistik** untuk menutupnya. Pilihan ini diingat oleh browser tablet.

| Baris | Artinya |
|---|---|
| Perkiraan delay | antrian PC + setengah rtt + buffer + decode + 1 frame. Perkiraan, tanpa waktu tangkap layar dan tampil di layar tablet. |
| PC | fps yang keluar dari encoder (turun saat layar diam, maksimal sebesar `-fps`) dan antrian (berapa ms encoder tertinggal; 0 = sanggup). |
| Wi-Fi | rtt lewat data channel, paket hilang, bitrate yang diterima, dan batas bitrate yang sedang dipakai PC. |
| Tablet | fps yang di-decode, jitter buffer (dan targetnya; berapa kali tablet sudah menyambung ulang untuk mengosongkannya), waktu decode per frame, frame yang dibuang. |
| Video | tiba→tampil: lama frame di tablet dari diterima sampai tampil. Tertinggal: seberapa jauh frame sekarang di belakang frame tercepat sejak tersambung; kalau angka ini terus naik, delay menumpuk di suatu tempat. |
| Input | pesan input per detik, data yang belum terkirim di saluran input (harus dekat 0), dan rtt lewat saluran cepat. Rtt biasa jauh di atas rtt cepat berarti saluran input tertahan. |
| Penyebab utama | tebakan kasar dari angka di atas, dengan saran. |

Selama statistik tampil, angka yang sama ditulis ke terminal PC setiap 5 detik (baris `statistik ...`), bersama lama PC menyuntikkan input ke GNOME dan antrean data dari PC ke tablet.

## Keamanan

- URL berisi token acak. Tanpa token yang benar, halaman tetap terbuka tapi video dan input ditolak.
- Siapa pun yang punya URL lengkap bisa **melihat monitor virtual dan mengirim sentuhan/klik** ke komputer. Jangan bagikan URL-nya; token berganti setiap aplikasi dijalankan ulang.
- Lalu lintas web memakai HTTP biasa (bukan HTTPS). Video WebRTC-nya sendiri terenkripsi (DTLS-SRTP), tapi token di URL bisa terlihat oleh orang lain di jaringan yang sama. Pakai di jaringan yang kamu percaya.
- GNOME menampilkan ikon "layar sedang dibagikan" di top bar selama aplikasi berjalan.

## Apa yang sudah dan belum diuji

Sudah (otomatis, `go test ./...`, di Ubuntu 24.04 tanpa desktop):

- Pipeline GStreamer (pola uji → x264 → H.264) berjalan dan frame-nya dibaca utuh per frame.
- Klien WebRTC (pion, dengan alur yang sama seperti halaman web) tersambung lewat satu port UDP, menerima keyframe dan frame H.264, dan sentuhan/klik yang dikirim sampai ke server.
- Token salah ditolak (401).
- Urutan panggilan D-Bus ke Mutter (CreateSession, RecordVirtual, Start, PipeWireStreamAdded, input, Stop), diuji terhadap **Mutter palsu** di bus D-Bus pribadi.
- Binary dibuild untuk linux/amd64 dan linux/arm64, tanpa cgo; library GStreamer dimuat saat berjalan.
- Pembaca PipeWire sendiri menerima frame dari sumber PipeWire uji (bukan GNOME) dan meneruskannya ke encoder pada fps yang dipilih. Pembacaan data kursor (posisi, gambar, kursor disembunyikan) diuji dengan data buatan; pesan kursor sampai ke klien WebRTC.

Belum (butuh desktop GNOME sungguhan dan tablet):

- Apakah Mutter di versimu benar-benar membuat monitor virtual dengan ukuran dari `-size`.
- Sentuhan dan klik dari tablet benar-benar mendarat di posisi yang tepat di monitor virtual.
- Halaman web di Safari iPad / Chrome Android (sintaks JavaScript sudah dicek, tapi belum dibuka di browser sungguhan).
- Latensi dan beban CPU di komputermu.
- Encoder `va` (tidak ada GPU di lingkungan uji).
- Kursor dari GNOME sungguhan: sumber PipeWire uji tidak mengirim data kursor, jadi bentuk dan posisinya baru teruji di desktopmu. Kalau ada masalah, jalankan dengan `-cursor-local=false`.

Urutan uji yang disarankan di komputermu:

```bash
./tablet-display -version
./tablet-display -backend test           # 1. jaringan + browser tablet
./tablet-display -input=false            # 2. monitor virtual, tampilan saja
./tablet-display                         # 3. dengan sentuhan
```

## Troubleshooting

| Gejala | Coba |
|---|---|
| `tidak ada backend yang cocok` | Pastikan sesi Wayland GNOME (`echo $XDG_SESSION_TYPE $XDG_CURRENT_DESKTOP`). Di X11 belum didukung. |
| `elemen GStreamer belum terpasang` | Install paket yang disebut di pesannya. |
| `RecordVirtual: ...` error | GNOME terlalu lama, atau Mutter versimu menolak properti. Kirim pesan error lengkapnya. |
| Tablet tidak bisa membuka halaman | Cek IP (pakai IP lain yang tercetak), firewall (`8787/tcp`), atau Wi-Fi kantor memblokir antar-perangkat (client isolation). Coba hotspot HP untuk membandingkan. |
| Halaman terbuka, video tidak muncul / "Koneksi putus" | UDP 8787 diblokir firewall. Buka `8787/udp`. |
| Log bilang "port 8787 sudah dipakai, pindah ke port 8788" | Normal: ada program lain di 8787, jadi dipakai port kosong berikutnya. URL dan QR sudah memakai port baru. Buka port itu di firewall, atau pilih sendiri dengan `-port`. |
| Video muncul tapi hanya update saat klik (Ubuntu 26.04) | Dilaporkan di GNOME terbaru: virtual monitor tidak update saat kursor bergerak. Workaround: tambahkan `export MUTTER_DEBUG_DISABLE_HW_CURSORS=1` ke `~/.profile`, lalu logout/login. |
| Kursor tidak muncul di tablet, atau `encoder berhenti` setelah update | Jalankan dengan `-cursor-local=false` (kursor kembali di video) dan kirim log terminalnya. |
| Gambar buram | Pakai `-size` sesuai saran halaman, naikkan `-bitrate`. |
| Patah-patah / CPU tinggi | Turunkan `-size`/`-fps`, atau `-encoder va` kalau ada GPU Intel/AMD. |
| Layar hitam ~1 detik saat baru tersambung | Normal: menunggu keyframe berikutnya (`-gop`). |
| Sentuhan tidak berpengaruh | Pastikan `-input` tidak dimatikan; lihat log terminal untuk `input ... gagal`. |

### Alternatif tanpa aplikasi ini

GNOME punya Remote Desktop (RDP) bawaan yang bisa membuat monitor extend (pengaturan `screen-share-mode` = `extend` di gnome-remote-desktop, tergantung versi GNOME). Kekurangannya, tablet perlu aplikasi klien RDP, bukan sekadar browser.

## Struktur kode

```
cmd/tablet-display/          main: flag, preflight, URL + QR, siklus hidup
internal/display/            interface Backend/Session/Input (bagian khusus OS)
internal/display/mutter/     backend GNOME: D-Bus ScreenCast + RemoteDesktop Mutter
internal/display/testsrc/    backend pola uji (videotestsrc), untuk cek jaringan
internal/encoder/            proses encoder (library GStreamer, cadangan gst-launch-1.0),
                             pembaca PipeWire + kursor, membaca frame H.264 (GDP)
internal/server/             HTTP + WebRTC (pion), input dan kursor lewat data channel,
                             bitrate otomatis
internal/server/web/         halaman tablet (di-embed ke binary)
internal/netutil/            mencari IP LAN
```

Menambah platform lain berarti menulis `display.Backend` baru yang:

1. membuat monitor virtual,
2. mengembalikan sumber GStreamer untuk menangkapnya (`GStreamerSource()`, misalnya `d3d11screencapturesrc` di Windows), dan
3. (opsional) mengirim input.

Encoder, WebRTC, dan halaman web dipakai ulang apa adanya. Catatan: di Windows, membuat monitor virtual butuh driver layar virtual (Indirect Display Driver) yang ditandatangani; di macOS hanya ada API tidak resmi.

## Tes

```bash
go test ./...
```

Tes end-to-end butuh `gst-launch-1.0` (plugin base, good, bad, ugly) dan tes Mutter palsu butuh `dbus-daemon`; kalau tidak ada, tesnya dilewati.
