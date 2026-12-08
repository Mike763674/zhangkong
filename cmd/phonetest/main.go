// Command phonetest plays the phone against a running host: it pairs (if
// needed), connects, answers the host's offer, receives the video and the
// control channel for a while and reports what it got.
//
// It goes through the server of the host installed on this PC (read from
// that host's config.json, which only administrators can read), or the one
// of -url and -pin. A test server of one's own reached without its pin (or
// at a ws:// address) needs -insecure.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"palmdesk/internal/pake"
	"palmdesk/internal/proto"
	"palmdesk/internal/sigclient"
)

type state struct {
	HostID  string `json:"hostId"`
	HostPub string `json:"hostPub"`
}

// hostServer is the server the host installed on this PC registers with,
// and its pin: what the simulated phone needs to reach that host. They are
// read from the host's config.json (for administrators only, as the host
// itself is).
func hostServer() (url, pin string) {
	var c struct{ Server, Pin string }
	if b, err := os.ReadFile(filepath.Join(os.Getenv("ProgramData"), "palmdesk", "config.json")); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c.Server, c.Pin
}

func main() {
	defaultURL, defaultPin := hostServer()
	url := flag.String("url", defaultURL, "server (default: the one of the host installed on this PC)")
	pin := flag.String("pin", defaultPin, "server pin (default: likewise)")
	insecure := flag.Bool("insecure", false, "go without a pin, or to a ws:// URL: the server is not checked (a test server of your own)")
	dir := flag.String("dir", ".", "where to keep the test phone's key and pairing")
	code := flag.String("code", "", "pairing code (first run)")
	pairOnly := flag.Bool("pair-only", false, "pair (with -code) and stop: no session")
	secs := flag.Int("t", 10, "seconds to receive")
	relay := flag.Bool("relay", false, "force the TURN relay")
	w := flag.Int("w", 1080, "screen width")
	h := flag.Int("h", 2400, "screen height")
	scale := flag.Int("scale", 150, "scale percent")
	fps := flag.Int("fps", 0, "pictures a second to ask for (90 or 120; 0: do not say)")
	ver := flag.Int("v", 2, "protocol version to claim (from 6 on the PC offers H.265, which this client takes too)")
	only264 := flag.Bool("h264", false, "take H.264 only, whatever is offered (with -v 6: a newer app on a phone without an H.265 decoder)")
	flag.Parse()
	if *url == "" || (*pin == "" && !*insecure) {
		log.Fatal("no server: pass -url wss://HOST:PORT/ws and -pin (or run this as an administrator on the PC whose host it is to reach; -insecure for a test server without a pin)")
	}

	key, err := proto.LoadOrCreateKey(filepath.Join(*dir, "phonetest.key"))
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	c, err := sigclient.Dial(ctx, sigclient.Config{URL: *url, Pin: *pin, Insecure: *insecure, Role: proto.RolePhone, Name: "phonetest", Key: key})
	if err != nil {
		log.Fatal("dial: ", err)
	}
	fmt.Println("connected to server as", c.ID)
	stPath := filepath.Join(*dir, "phonetest.json")
	var st state
	if b, err := os.ReadFile(stPath); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	next := func(want string) proto.Msg {
		for {
			select {
			case m, ok := <-c.Messages():
				if !ok {
					log.Fatalf("server closed: %v", c.Err())
				}
				if m.T == proto.TError {
					log.Fatalf("server error: %s", m.Err)
				}
				if want == "" || m.T == want {
					return m
				}
			case <-time.After(30 * time.Second):
				log.Fatalf("timeout waiting for %s", want)
			}
		}
	}
	if st.HostID == "" {
		if *code == "" {
			log.Fatal("not paired: pass -code")
		}
		// The first three digits find the PC; that all nine are known is
		// proved both ways with a key exchange (see proto.PairOpen).
		if len(*code) != 9 {
			log.Fatal("the pairing code is nine digits")
		}
		side, x, err := pake.NewPhone(*code)
		if err != nil {
			log.Fatal(err)
		}
		_ = c.Send(proto.New(proto.TPairClaim, proto.PairClaim{Code: (*code)[:3], Name: "phonetest", X: base64.StdEncoding.EncodeToString(x)}))
		var p proto.Paired
		_ = next(proto.TPaired).Decode(&p)
		y, _ := base64.StdEncoding.DecodeString(p.Y)
		mac, _ := base64.StdEncoding.DecodeString(p.Mac)
		myPub := proto.PubB64(&key.PublicKey)
		keys, err := side.Finish(y, proto.PairContext(proto.IDOf(myPub), p.HostID, myPub, p.HostPub))
		if err != nil || proto.IDOf(p.HostPub) != p.HostID || !pake.Check(mac, keys.PCConfirm) {
			log.Fatalf("pairing: the PC did not prove that it knows the code (%v)", err)
		}
		_ = c.Send(proto.New(proto.TPairConfirm, proto.PairConfirm{HostID: p.HostID, Mac: base64.StdEncoding.EncodeToString(keys.PhoneConfirm)}))
		var done proto.Paired
		if _ = next(proto.TPaired).Decode(&done); done.HostID != p.HostID {
			log.Fatal("pairing: the PC did not say that it keeps this phone")
		}
		st = state{HostID: p.HostID, HostPub: p.HostPub}
		b, _ := json.Marshal(st)
		_ = os.WriteFile(stPath, b, 0o600)
		fmt.Println("paired with", p.HostName, p.HostID)
	}
	if *pairOnly {
		fmt.Println("this test phone:", proto.IDOf(proto.PubB64(&key.PublicKey)))
		return
	}
	hostPub, err := proto.ParsePub(st.HostPub)
	if err != nil {
		log.Fatal(err)
	}

	sid := fmt.Sprintf("t%015x", time.Now().UnixNano())
	o := map[string]int{"w": *w, "h": *h, "scale": *scale, "v": *ver}
	if *fps > 0 {
		o["fps"] = *fps
	}
	opts, _ := json.Marshal(o)
	t0 := time.Now()
	cd, _ := json.Marshal(proto.Connect{HostID: st.HostID, Opts: opts})
	_ = c.Send(proto.Msg{T: proto.TConnect, Sid: sid, D: cd})
	am := next(proto.TAccept)
	fmt.Printf("accepted after %v\n", time.Since(t0).Round(time.Millisecond))

	// TURN credentials come with the accept; the welcome only has STUN.
	servers := c.ICE
	var acc proto.Accept
	if am.Decode(&acc) == nil && len(acc.ICE) > 0 {
		servers = acc.ICE
	}
	var ice []webrtc.ICEServer
	for _, s := range servers {
		ice = append(ice, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	cfg := webrtc.Configuration{ICEServers: ice}
	if *relay {
		cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	api := webrtc.NewAPI()
	if *only264 {
		m := &webrtc.MediaEngine{}
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
			PayloadType:        102,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			log.Fatal(err)
		}
		api = webrtc.NewAPI(webrtc.WithMediaEngine(m))
	}
	pc, err := api.NewPeerConnection(cfg)
	if err != nil {
		log.Fatal(err)
	}
	sign := func(kind, payload string) {
		sig, _ := proto.Sign(key, proto.SignalPayload(sid, kind, payload))
		d, _ := json.Marshal(proto.Signal{Kind: kind, Payload: payload, Sig: sig})
		_ = c.Send(proto.Msg{T: proto.TSignal, Sid: sid, D: d})
	}
	var pendMu sync.Mutex
	var remoteSet bool
	var pending []webrtc.ICECandidateInit
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand != nil {
			b, _ := json.Marshal(cand.ToJSON())
			sign("candidate", string(b))
		}
	})
	var packets, bytes, frames atomic.Int64
	var firstVideo atomic.Int64
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		fmt.Printf("track: %s %s\n", tr.Kind(), tr.Codec().MimeType)
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			if firstVideo.Load() == 0 {
				firstVideo.Store(int64(time.Since(t0)))
			}
			packets.Add(1)
			bytes.Add(int64(len(p.Payload)))
			if p.Marker {
				frames.Add(1)
			}
		}
	})
	var rtts []time.Duration
	var rttMu sync.Mutex
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnOpen(func() {
			fmt.Printf("datachannel %q open after %v\n", dc.Label(), time.Since(t0).Round(time.Millisecond))
			go func() {
				for i := 0; i < 20; i++ {
					b, _ := json.Marshal(map[string]any{"t": "ping", "ts": time.Now().UnixNano()})
					_ = dc.SendText(string(b))
					time.Sleep(250 * time.Millisecond)
				}
			}()
		})
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			var v map[string]any
			_ = json.Unmarshal(m.Data, &v)
			switch v["t"] {
			case "pong":
				ts := int64(v["ts"].(float64))
				rttMu.Lock()
				rtts = append(rtts, time.Duration(time.Now().UnixNano()-ts))
				rttMu.Unlock()
			case "wins":
				list, _ := v["list"].([]any)
				fmt.Printf("windows: %d\n", len(list))
				for i, it := range list {
					if i >= 6 {
						break
					}
					m := it.(map[string]any)
					fmt.Printf("  - %v | %v\n", m["exe"], m["title"])
				}
			default:
				fmt.Printf("ctrl: %s\n", string(m.Data))
			}
		})
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		fmt.Printf("connection %s after %v\n", s, time.Since(t0).Round(time.Millisecond))
		if s == webrtc.PeerConnectionStateConnected {
			if pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
				fmt.Printf("path: local %s %s ↔ remote %s %s\n", pair.Local.Typ, pair.Local.Address, pair.Remote.Typ, pair.Remote.Address)
			}
		}
	})

	deadline := time.After(time.Duration(*secs)*time.Second + 15*time.Second)
	started := false
	var startAt time.Time
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				log.Fatal("server closed")
			}
			switch m.T {
			case proto.TSignal:
				var sg proto.Signal
				_ = m.Decode(&sg)
				if !proto.Verify(hostPub, proto.SignalPayload(sid, sg.Kind, sg.Payload), sg.Sig) {
					log.Fatal("bad host signature on ", sg.Kind)
				}
				switch sg.Kind {
				case "offer":
					if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sg.Payload}); err != nil {
						log.Fatal(err)
					}
					ans, err := pc.CreateAnswer(nil)
					if err != nil {
						log.Fatal(err)
					}
					_ = pc.SetLocalDescription(ans)
					sign("answer", ans.SDP)
					pendMu.Lock()
					remoteSet = true
					for _, cand := range pending {
						_ = pc.AddICECandidate(cand)
					}
					pending = nil
					pendMu.Unlock()
				case "candidate":
					var cand webrtc.ICECandidateInit
					_ = json.Unmarshal([]byte(sg.Payload), &cand)
					pendMu.Lock()
					if remoteSet {
						_ = pc.AddICECandidate(cand)
					} else {
						pending = append(pending, cand)
					}
					pendMu.Unlock()
				}
			case proto.TBye:
				fmt.Println("host ended session:", m.Err)
				os.Exit(1)
			}
		case <-tick.C:
			if !started && frames.Load() > 0 {
				started = true
				startAt = time.Now()
			}
			if started && time.Since(startAt) > time.Duration(*secs)*time.Second {
				el := time.Since(startAt).Seconds()
				fmt.Printf("first video packet after %v\n", time.Duration(firstVideo.Load()).Round(time.Millisecond))
				fmt.Printf("received %d frames (%.1f fps), %d packets, %.2f Mbps\n", frames.Load(), float64(frames.Load())/el, packets.Load(), float64(bytes.Load())*8/el/1e6)
				rttMu.Lock()
				if len(rtts) > 0 {
					var sum time.Duration
					min := rtts[0]
					for _, r := range rtts {
						sum += r
						if r < min {
							min = r
						}
					}
					fmt.Printf("control round trip: avg %v, min %v over %d pings\n", (sum / time.Duration(len(rtts))).Round(100*time.Microsecond), min.Round(100*time.Microsecond), len(rtts))
				}
				rttMu.Unlock()
				_ = c.Send(proto.Msg{T: proto.TBye, Sid: sid})
				_ = pc.Close()
				time.Sleep(500 * time.Millisecond)
				return
			}
		case <-deadline:
			log.Fatal("timed out: no video")
		}
	}
}
