// Command server is the palmdesk rendezvous server: it pairs phones with
// hosts, relays their WebRTC signaling and runs a TURN relay for when the two
// cannot reach each other directly.
//
// One port number serves everything: on TCP, connections that start with a
// TLS handshake go to the signaling WebSocket and everything else to TURN; on
// UDP it is STUN/TURN.
package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pion/turn/v5"

	"palmdesk/internal/proto"
)

func main() {
	listen := flag.String("listen", ":3478", "TCP+UDP listen address")
	publicIP := flag.String("public-ip", "", "public IPv4 address handed out for TURN relays")
	dataDir := flag.String("data", "/var/lib/palmdesk", "state directory (TLS key, TURN secret)")
	relayMin := flag.Int("relay-min", 49160, "lowest UDP port for TURN relays")
	relayMax := flag.Int("relay-max", 49200, "highest UDP port for TURN relays")
	relayBind := flag.String("relay-bind", "0.0.0.0", "local address TURN relay sockets bind to")
	stunExtra := flag.String("stun", "stun:stun.chat.bilibili.com:3478,stun:stun.miwifi.com:3478", "extra STUN URLs for clients, comma separated")
	udpPublic := flag.Bool("udp-public", false, "advertise STUN and TURN over UDP (only if the provider lets UDP in)")
	dlDir := flag.String("downloads", "/opt/palmdesk/dl", "folder of <token>.apk files served at http://host:port/dl/<token>")
	printPin := flag.Bool("print-pin", false, "print the TLS certificate pin and exit")
	hostsFlag := flag.String("hosts", "", "host IDs allowed to register, comma separated (also read from <data>/hosts); empty allows any, but then nobody gets TURN relay credentials")
	open := flag.Bool("open", false, "hand out TURN relay credentials even without a host allow list (to anyone who registers a key as a host: an open relay)")
	releasePub := flag.String("release-pub", "", "base64 public key that signs app updates (default: <data>/release.pub)")
	flag.Parse()

	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(memoryLimit)
	}
	if net.ParseIP(*publicIP).To4() == nil {
		log.Fatal("-public-ip must be an IPv4 address")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	cert, pin, err := loadOrCreateCert(*dataDir, *publicIP)
	if err != nil {
		log.Fatal(err)
	}
	if *printPin {
		fmt.Println(pin)
		return
	}
	secret, err := loadOrCreateSecret(filepath.Join(*dataDir, "turn.secret"))
	if err != nil {
		log.Fatal(err)
	}
	_, port, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatal(err)
	}

	var extra []string
	for _, s := range strings.Split(*stunExtra, ",") {
		if s = strings.TrimSpace(s); s != "" {
			extra = append(extra, s)
		}
	}
	allow := map[string]bool{}
	ids := *hostsFlag
	if b, err := os.ReadFile(filepath.Join(*dataDir, "hosts")); err == nil {
		ids += "\n" + string(b)
	}
	for _, id := range strings.FieldsFunc(ids, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' || r == ' ' }) {
		allow[strings.ToLower(id)] = true
	}
	switch {
	case len(allow) == 0 && *open:
		log.Printf("warning: no host allow list, and -open: any host key may register and use the TURN relay")
	case len(allow) == 0:
		log.Printf("warning: no host allow list (-hosts or %s): any host key may register, but no host or phone gets TURN relay credentials, so sessions that need the relay fail; put the host IDs (logged as hosts connect) into that file and restart (a test server may run with -open instead)", filepath.Join(*dataDir, "hosts"))
	}
	upd, err := newUpdates(*dataDir, *releasePub)
	if err != nil {
		log.Fatal(err)
	}
	if upd.pub == nil {
		log.Printf("warning: no release key; app update publishing is disabled")
	}
	h := newHub(secret, *publicIP, port, extra, *udpPublic, allow, *open)

	// TCP: split TLS (signaling) from TURN-over-TCP by the first byte.
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	rt := newRouter(ln.Addr())
	go rt.serve(ln)
	go serveDownloads(rt.http, *dlDir, upd)

	udp, err := net.ListenPacket("udp4", *listen)
	if err != nil {
		log.Fatal(err)
	}

	gen := udpRelays{
		RelayAddressGenerator: &turn.RelayAddressGeneratorPortRange{
			RelayAddress: net.ParseIP(*publicIP),
			Address:      *relayBind,
			MinPort:      uint16(*relayMin),
			MaxPort:      uint16(*relayMax),
		},
		self: net.ParseIP(*publicIP), min: *relayMin, max: *relayMax,
	}
	perm := func(_ net.Addr, peer net.IP) bool { return allowedPeer(peer, *publicIP) }
	ts, err := turn.NewServer(turn.ServerConfig{
		Realm:             realm,
		AuthHandler:       h.turnAuth,
		EventHandler:      turn.EventHandler{OnAuth: rt.turns.onAuth},
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: udp, RelayAddressGenerator: gen, PermissionHandler: perm}},
		ListenerConfigs:   []turn.ListenerConfig{{Listener: rt.turn, RelayAddressGenerator: gen, PermissionHandler: perm}},
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", h.serveWS)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	upd.register(mux)
	srv := newTLSServer(mux, cert)
	go func() {
		if err := srv.ServeTLS(rt.tls, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	log.Printf("palmdesk server on %s (tcp+udp), relays %s:%d-%d, pin %s", *listen, *publicIP, *relayMin, *relayMax, pin)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	_ = ts.Close()
	_ = ln.Close()
}

const realm = "palmdesk"

// newTLSServer is the server of the TLS connections (see router): signaling
// and updates, with handler h.
func newTLSServer(h http.Handler, cert tls.Certificate) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       httpIdle, // (not a WebSocket's concern: it takes the connection over)
		MaxHeaderBytes:    maxHeaderBytes,
		Protocols:         http1(),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ErrorLog:          log.New(discard{}, "", 0),
	}
}

// memoryLimit is what the Go runtime keeps its memory to (unless GOMEMLIMIT
// says otherwise), collecting garbage more often as it comes near: under the
// MemoryMax=256M of the systemd unit, with room for the rest of the process.
// Left to itself, the runtime lets the heap grow to twice what is in use
// before it collects, and under a load the limits on connections allow (see
// connCounts, maxQueued) the kernel would end the process first.
const memoryLimit = 192 << 20

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// allowedPeer keeps TURN from being used to reach the server's own private
// networks or loopback services. The server's public address stays allowed
// so two relays on this server can talk to each other.
func allowedPeer(ip net.IP, publicIP string) bool {
	if ip.Equal(net.ParseIP(publicIP)) {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1]&0xc0 == 64 { // 100.64.0.0/10
			return false
		}
		if v4[0] == 0 || v4[0] >= 240 {
			return false
		}
	}
	return true
}

// udpRelays hands out UDP relays only. A TCP relay (RFC 6062), which no
// WebRTC client asks for (pion and libwebrtc allocate UDP relays, over TCP
// too), would let a client open TCP connections from this server to any
// port allowedPeer lets through, the server's own included.
type udpRelays struct {
	turn.RelayAddressGenerator
	self     net.IP // this server's public address (-public-ip)
	min, max int    // its relay ports
}

var errNoTCPRelays = errors.New("no TCP relays")

func (udpRelays) AllocateListener(turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errNoTCPRelays
}

func (udpRelays) AllocateConn(turn.AllocateConnConfig) (net.Conn, error) {
	return nil, errNoTCPRelays
}

func (g udpRelays) AllocatePacketConn(conf turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	pc, addr, err := g.RelayAddressGenerator.AllocatePacketConn(conf)
	if err != nil {
		return nil, nil, err
	}
	return selfGuard{PacketConn: pc, self: g.self, min: g.min, max: g.max}, addr, nil
}

// selfGuard is a relay that sends to this server's own address only on to
// another relay (a phone and a PC that both relay here). allowedPeer lets
// the address through for that, and a TURN permission knows no ports: the
// rest of the server's UDP ports (its own TURN port, whatever else listens
// on all its addresses) would be in reach through the relay.
type selfGuard struct {
	net.PacketConn
	self     net.IP
	min, max int
}

// (A UDP socket sends to nothing but a *net.UDPAddr.)
func (g selfGuard) WriteTo(p []byte, addr net.Addr) (int, error) {
	if u, ok := addr.(*net.UDPAddr); ok && u.IP.Equal(g.self) && (u.Port < g.min || u.Port > g.max) {
		return len(p), nil // dropped, as UDP may be
	}
	return g.PacketConn.WriteTo(p, addr)
}

var tokenRe = regexp.MustCompile(`^/dl/([0-9a-f]{32})$`)

// serveDownloads serves app downloads for the first install over plain HTTP.
// The URL carries an unguessable token: either a file <token>.apk in dir, or
// the first 32 hex digits of the published APK's SHA-256.
func serveDownloads(l net.Listener, dir string, upd *updates) {
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		m := tokenRe.FindStringSubmatch(r.URL.Path)
		if m == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(dir, m[1]+".apk"))
		if err != nil {
			if p, ok := upd.apkForToken(m[1]); ok {
				f, err = os.Open(p)
			}
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set("Content-Disposition", `attachment; filename="zhangkong.apk"`)
		http.ServeContent(w, r, "zhangkong.apk", fi.ModTime(), f)
		log.Printf("download %s… by %s", m[1][:6], r.RemoteAddr)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: httpIdle, MaxHeaderBytes: maxHeaderBytes, ErrorLog: log.New(discard{}, "", 0)}
	_ = srv.Serve(l)
}

// router hands each TCP connection on to the server for its kind, as its
// first byte tells, and counts it (see connCounts).
type router struct {
	counts          *connCounts
	tls, turn, http *chanListener
	turns           *turnConns

	firstWait, signInWait, stall time.Duration // firstWait, turnSignInWait and httpStall (tests shorten them)
}

func newRouter(addr net.Addr) *router {
	return &router{
		counts: newConnCounts(),
		tls:    newChanListener(addr), turn: newChanListener(addr), http: newChanListener(addr),
		turns:     newTurnConns(),
		firstWait: firstWait, signInWait: turnSignInWait, stall: httpStall,
	}
}

func (r *router) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		addr := addrKey(c.RemoteAddr())
		if !r.counts.take(addr, kindNew) {
			_ = c.Close()
			continue
		}
		go r.route(&countedConn{Conn: c, counts: r.counts, addr: addr, kind: kindNew}, time.Now())
	}
}

// route waits for the first byte of c, which was opened at opened.
func (r *router) route(c *countedConn, opened time.Time) {
	_ = c.SetReadDeadline(opened.Add(r.firstWait))
	br := bufio.NewReaderSize(c, 4096)
	b, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var pc net.Conn = &peekConn{Conn: c, r: br}
	target, kind := r.turn, kindTURNWait
	switch b[0] {
	case 0x16: // TLS handshake record
		target, kind = r.tls, kindTLS
	case 'G', 'H': // plain HTTP GET/HEAD (a TURN connection always opens with a STUN message)
		target, kind = r.http, kindHTTP
	}
	if !c.become(kind) {
		_ = c.Close()
		return
	}
	if kind == kindTURNWait {
		// pion sets no deadlines on a TURN connection: turnConn does.
		pc = r.turns.add(pc, c, opened.Add(r.signInWait))
	} else {
		// The HTTP servers' timeouts are for reading: stallConn's for writing.
		pc = &stallConn{Conn: pc, stall: r.stall}
	}
	if !target.push(pc) {
		_ = pc.Close()
	}
}

type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekConn) Read(b []byte) (int, error) { return p.r.Read(b) }

type chanListener struct {
	addr   net.Addr
	ch     chan net.Conn
	once   sync.Once
	closed chan struct{}
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{addr: addr, ch: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.closed:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// loadOrCreateCert returns the server's long-lived self-signed certificate
// and its SPKI pin, creating them on first run.
func loadOrCreateCert(dir, ip string) (tls.Certificate, string, error) {
	certPath, keyPath := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if _, err := os.Stat(certPath); errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		tmpl := &x509.Certificate{
			SerialNumber: serial,
			Subject:      pkix.Name{CommonName: "palmdesk"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().AddDate(20, 0, 0),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			IPAddresses:  []net.IP{net.ParseIP(ip)},
			DNSNames:     []string{"palmdesk"},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		kder, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
			return tls.Certificate{}, "", err
		}
		if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
			return tls.Certificate{}, "", err
		}
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return tls.Certificate{}, "", err
	}
	cert.Leaf = leaf
	return cert, proto.SPKIPin(leaf), nil
}

func loadOrCreateSecret(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return b, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, os.WriteFile(path, b, 0o600)
}
