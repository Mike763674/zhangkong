//go:build windows

package host

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"palmdesk/internal/capture"
	"palmdesk/internal/proto"
	"palmdesk/internal/win"
)

// ProtocolVersion is what this host speaks on the control channel. 2 adds
// the mouse (touchpad) mode, pointer feedback, icons on request and pausing
// the video while the app is in the background; 3 adds two-finger scrolling
// by touch ("sp") and keyboard requests tied to clicks ("ask"); 4 adds
// smooth wheel scrolling paced on the PC ("sc") and the PC's address on the
// local network ("lan" in hello) for connecting without the server; 5 adds
// the shared clipboard ("clip"), pasting that suits the target ("paste")
// and files from the phone (a "file" data channel), see clip.go; 6 is a phone
// whose WebRTC receives H.265 (codec.go): only such a phone is offered it;
// 7 is a session that outlives its signaling link (the phone's connection to
// the server, or the direct link): the phone says "end" on the control
// channel, and its pings there say it is alive (watchAlive); 8 is a phone
// that tells what its connection did ("log": the lines go into this log,
// marked "phone:") and that tries, when asked, whether this PC's own
// address can be reached from where it is ("reach", see reach.go); 9 is a
// phone that signs its connect and its bye through the server, and a PC
// that signs its accept, reject, bye and error on the local network (and
// says 9 in its lan-hello), see connauth.go.
const ProtocolVersion = 9

// phoneLogMax is how many lines of its own a phone may put into the log in
// one session.
const phoneLogMax = 600

// ctrlSilence is how long a phone that speaks protocol 7 may say nothing on
// the control channel (it pings every two seconds) before the PC takes it
// for gone.
const ctrlSilence = 20 * time.Second

// keyAskQuiet: a key frame request that comes when nothing was sent for this
// long is not about a lost picture. Frames go out only when the screen
// changes, and a phone that has seen none for three seconds asks for a key
// frame by itself; there is nothing new to show it.
const keyAskQuiet = 1500 * time.Millisecond

// playoutURI is the RTP header extension that tells the phone how long it
// may hold frames back before showing them.
const playoutURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// panContact is the touch contact id used for two-finger scrolling by touch.
const panContact = 99

// clickWindow is how soon after a click a text field must have the focus
// for the click to ask for the keyboard. Focus that comes later is not the
// click's doing: a rename box after a slow double-click, an app moving
// focus by itself.
const clickWindow = 450 * time.Millisecond

// clickMark is the phone's last click, kept until a text field claims it.
type clickMark struct {
	at    time.Time
	x, y  int32
	live  bool
	touch bool   // a tap of a finger (touch mode), not the pointer's click
	why   string // why a click in a terminal did not ask, logged when it expires
}

type touchStart struct {
	at   time.Time
	x, y int32
}

// ConnectOpts is what the phone asks for when it connects.
type ConnectOpts struct {
	W     int      `json:"w"`     // screen width in physical pixels
	H     int      `json:"h"`     // screen height in physical pixels
	Scale int      `json:"scale"` // Windows display scaling, percent
	Modes [][2]int `json:"modes,omitempty"`
	V     int      `json:"v,omitempty"` // the app's protocol version
	// FPS is the most pictures a second the phone asks for: what its screen
	// refreshes at and its decoder takes at this size (0: 60). The display
	// then runs at 90 or 120 Hz and the encoder follows.
	FPS int `json:"fps,omitempty"`
	// Audio asks for the PC's sound on an audio track (see audio.go).
	Audio bool `json:"audio,omitempty"`
}

// rateFor is the refresh rate for a phone that asks for fps pictures a
// second: 60, 90 or 120 Hz.
func rateFor(fps int) int {
	switch {
	case fps >= 120:
		return 120
	case fps >= 90:
		return 90
	}
	return 60
}

const h264Fmtp = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"

// Session is one phone connected to this PC.
type Session struct {
	a         *Agent
	sid       string
	phoneID   string
	phoneName string
	phonePub  *ecdsa.PublicKey
	opts      ConnectOpts
	ice       []proto.ICEServer
	out       func(proto.Msg) error // signaling back to the phone (server or local network)
	via       string
	steady    bool                // the encoder keeps every picture to its share of the ceiling (see steadyFor)
	thumbs    map[uint64][32]byte // the thumbnail last sent of each window

	// The PC's sound (audio.go).
	atrack   *webrtc.TrackLocalStaticRTP // nil: the phone did not ask for it
	audioOn  bool                        // the phone wants it now
	apump    *audioPump                  // what captures and sends it: the latest run, ending once its quit is closed
	aLine    audioLine                   // the track's sequence numbers and timestamps, over all runs
	aPackets atomic.Int64                // packets sent
	hz       int                         // the refresh rate the phone's display runs at: the most pictures a second
	log      *log.Logger
	t0       time.Time
	st       *stream
	wheel    *wheelScroller

	mu           sync.Mutex
	pc           *webrtc.PeerConnection
	ctrl         *webrtc.DataChannel
	mon          win.Monitor
	places       *win.Placements
	leased       bool
	askedHz      int           // the refresh rate the display was last asked for (rateFor): hz may be less (see rateServes)
	closeGrace   time.Duration // the grace the session ended with, for a display it got as it ended (see setupDisplay)
	videoReady   bool
	scale        int
	bitrate      int               // the encoder's ceiling now (see bitrate.go)
	chosen       int               // the phone's pick ("清晰度"), or the configured default
	path         pathKind          // how the picture travels
	lossCap      int               // a lower ceiling after the phone reported loss (0: none)
	lossRun      int               // receiver reports with loss in a row
	lossHeavy    int               // receiver reports with much loss in a row
	lossAt       time.Time         // when the ceiling last moved for loss
	lossSeen     time.Time         // the last report with loss
	lossQuiet    time.Time         // reports before this do not count (a burst just went out)
	phoneLines   int               // lines of its own the phone has put into the log
	reachCh      chan reachReply   // waits for the phone's word on a reach try (reach.go)
	lossWait     time.Duration     // how long without loss before the ceiling goes back up a step
	lossSum      float64           // the loss of the reports of lossRun, added up
	lossWas      float64           // the loss that brought the ceiling down last (a report's average)
	lossNow      float64           // the loss found at the lower ceiling when coming down did not help
	lossFrom     int               // the ceiling it came down from, while asking whether that helped (0: not asking)
	lossTried    int               // reports at the lower ceiling so far
	lossTriedSum float64           // their loss, added up
	lossDeaf     time.Time         // loss does not bring the ceiling down before this (it did not help)
	lossBytes    int64             // bytes sent when the last report came
	lossSaid     time.Time         // when the log last said what the line loses
	twice        bool              // every packet goes out twice (see twiceFrom)
	twiceUntil   time.Time         // until then
	twiceHold    time.Duration     // how long it is kept up after a lossy report
	twiceOff     time.Time         // when it was last turned off to see whether the line still loses
	twiceForced  int               // for tests: +1 always twice, -1 never (see TestLoss)
	lossRaised   time.Time         // when it last went back up
	lastCtrl     time.Time         // the phone's last word on the control channel
	pausedAt     time.Time         // when the app went to the background
	wantDisplay  *[4]int           // the newest screen size (and pictures a second) the phone asked for, not applied yet
	displayBusy  bool              // a display change is being applied
	codec        string            // capture.CodecH264 or CodecH265 (see codec.go)
	high         bool              // H.264 High profile rather than baseline
	trialAt      time.Time         // when the phone started getting this codec
	trialAsks    int               // key frame requests since
	trialLoss    bool              // lost packets reported since
	vsender      *webrtc.RTPSender // the video's sender
	paused       bool
	touch        *win.Touch
	remoteSet    bool
	pending      []webrtc.ICECandidateInit
	lastRestart  time.Time
	connected    bool
	sentIcons    map[string]bool
	click        clickMark // the phone's last click, until a text field claims it
	touchDown    map[int]touchStart
	focusKick    chan struct{}
	imeKick      chan struct{} // the phone's keyboard came up: look at the focused field now
	imeKnown     bool          // the phone says whether its keyboard is up
	imeOn        bool          // it is up
	panning      bool
	panUntil     time.Time    // pointer reports wait until a scroll settles
	inputs       chan ctrlMsg // the phone's input waiting for the worker that carries it out, which the first starts (input.go)
	inDropped    atomic.Int64 // input dropped since the worker last caught up (see inputQueue)
	inRun        atomic.Pointer[inputRun]
	inLeft       atomic.Int32 // input messages given up on that still run; inRun: the one the worker is carrying out now (see inputSlow)
	notPastedAt  time.Time    // when the phone last heard that text it sent was not pasted (see textNotPasted)
	buttons      heldButtons  // the mouse buttons held down for the phone, and their modifier keys
	ptrMu        sync.Mutex   // held around a move of the pointer for the phone, and a put back (before mu)
	backSeq      int          // the last put back of the pointer after a scroll by touch (see putBack)
	bgTimer      *time.Timer
	lastMove     time.Time // the phone's last pointer move
	lastSet      [2]int32  // where the phone put the pointer
	dispReady    chan struct{}
	tDisplay     time.Duration // when the display was ready, from t0
	tAnswer      time.Duration
	tConnected   time.Duration

	// The clipboard shared with the phone (clip.go) and what the control
	// channel carries in bulk (sendBulk); those down to ctrlFails under mu.
	clipLast     clipKey       // the text the phone gave the PC, or had from it, last (none: zero)
	clipGen      int           // what the phone sent that went on the PC's clipboard (copies, files), counted
	clipSeq      uintptr       // the clipboard's change counter as last accounted for (see pcNewer)
	clipUserAt   time.Time     // when the user copied what the clipboard held at clipSeq (zero: this program put it there, it was there before the session, or nothing)
	clipOwnNew   bool          // the phone's copy or files went on the clipboard, at a change counter not read yet (see clipOwnSeen)
	clipAgain    bool          // the phone is to hear of the PC's copy again (see keepPCCopy)
	unput        *phoneCopy    // text from the phone that could not go on the clipboard, to try again (see copyNotPut)
	unputTimer   *time.Timer   // drops unput once it is stale (see keepUnputLocked)
	unputSaid    time.Time     // when the phone last heard of such text in a toast (unputToast)
	unpastedSaid time.Time     // when it last heard in a toast that a paste was not made for it (unpastedToast)
	ctrlFails    int           // messages that could not be sent (the first few are logged)
	clipKick     chan struct{} // the clipboard watcher is to look at once (kickClip)
	clipHooks    clipHooks     // for tests
	bulkMu       sync.Mutex    // one bulk message at a time
	bulkOnce     sync.Once     // sets up bulkLow
	bulkLow      chan struct{} // the control channel's buffered amount fell to ctrlBulkLow

	once sync.Once
	done chan struct{}
}

func newSession(a *Agent, sid, phoneID, phoneName string, pub *ecdsa.PublicKey, opts ConnectOpts, ice []proto.ICEServer, out func(proto.Msg) error, via string) *Session {
	short := sid
	if len(short) > 8 {
		short = short[:8]
	}
	_, noHigh := phoneSteps(phoneID)
	codec := capture.CodecH264
	if opts.V >= 6 && startsWithH265(phoneID) {
		codec = capture.CodecH265 // its answers took it before: no H.264 picture first (codec.go)
	}
	s := &Session{
		a: a, sid: sid, phoneID: phoneID, phoneName: phoneName, phonePub: pub, opts: opts, ice: ice, out: out, via: via,
		log:       log.New(a.Log.Writer(), fmt.Sprintf("[%s] ", short), log.LstdFlags),
		t0:        time.Now(),
		chosen:    a.St.Cfg.Bitrate,
		codec:     codec,
		high:      !noHigh,
		touchDown: map[int]touchStart{},
		focusKick: make(chan struct{}, 1),
		imeKick:   make(chan struct{}, 1),
		clipKick:  make(chan struct{}, 1),
		dispReady: make(chan struct{}),
		done:      make(chan struct{}),
	}
	s.steady = steadyFor(pathUnknown, via)
	// Over the local network the ceiling there from the start, elsewhere
	// the configured one until the path is known (see targetBitrateLocked).
	s.bitrate = s.targetBitrateLocked()
	gentle := s.steady
	s.st = &stream{t0: s.t0, start: s.newEncoder, logf: s.log.Printf, first: s.firstPicture, bitrate: s.bitrate, gentle: gentle}
	s.st.broke = func() {
		// Another encoder is on its way, and with it a key frame in one big
		// burst (in a second or two: it has to start first): loss reported
		// around it does not count against the line.
		s.mu.Lock()
		s.lossQuiet = time.Now().Add(lossSettle + 2*time.Second)
		s.mu.Unlock()
	}
	if !a.St.Cfg.NoNudge {
		s.st.nudge = newNudger(win.Nudge)
	}
	return s
}

func (s *Session) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// watching reports whether the phone is connected with the app in front.
func (s *Session) watching() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.paused
}

// VideoStats counts what a session has sent so far.
type VideoStats struct {
	Frames int64 `json:"frames"`
	Bytes  int64 `json:"bytes"`
	// Nudges that had the screen composed again (see nudger), and the frames
	// they brought with nothing new in them: what the nudges cost.
	Nudges      int   `json:"nudges"`
	NudgeFrames int   `json:"nudgeFrames"`
	NudgeBytes  int64 `json:"nudgeBytes"`
}

func (s *Session) videoStats() VideoStats {
	var v VideoStats
	v.Frames, v.Bytes, _ = s.st.stats()
	v.Nudges, v.NudgeFrames, v.NudgeBytes = s.st.nudge.stats()
	return v
}

// newEncoder starts an encoder on the session's display.
func (s *Session) newEncoder(kind encKind) (*capture.Encoder, error) {
	s.mu.Lock()
	mon, br, high, codec, steady, hz := s.mon.Handle, s.bitrate, s.high, s.codec, s.steady, s.hz
	s.mu.Unlock()
	if mon == 0 {
		return nil, fmt.Errorf("no display yet")
	}
	o := EncoderOptions(s.a.St.Cfg, mon)
	o.Bitrate, o.High, o.Codec, o.Steady = br, high, codec, steady
	if hz > 60 {
		o.FPS, o.GOP = hz, 5*hz
	}
	if kind == kindStandby {
		o.KeyEvery = standbyKeyEvery
	}
	return capture.Start(o)
}

// firstPicture logs how long the phone waited for its first picture.
func (s *Session) firstPicture(held bool) {
	s.mu.Lock()
	d, a, c := s.tDisplay, s.tAnswer, s.tConnected
	s.mu.Unlock()
	from := "a new encoder"
	if held {
		from = "a kept picture"
	}
	ms := func(t time.Duration) int64 { return t.Milliseconds() }
	s.log.Printf("first picture %dms after the request, from %s (display %dms, answer %dms, connected %dms, via %s)", ms(time.Since(s.t0)), from, ms(d), ms(a), ms(c), s.via)
}

// noteClick records a left click (or a tap) from the phone at a desktop
// pixel, and has the focus watcher look right away.
func (s *Session) noteClick(x, y int32, touch bool) {
	s.mu.Lock()
	s.click = clickMark{at: time.Now(), x: x, y: y, live: true, touch: touch}
	s.mu.Unlock()
	select {
	case s.focusKick <- struct{}{}:
	default:
	}
}

func (s *Session) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Session) monitor() win.Monitor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mon
}

// Run sets up the display and the WebRTC connection side by side. The
// encoder starts as soon as the display is ready, so a picture is waiting
// when the connection comes up.
func (s *Session) Run() {
	defer func() {
		if r := recover(); r != nil {
			s.log.Printf("panic: %v", r)
			s.CloseWith("internal error", displayGrace)
		}
	}()
	if s.closed() {
		// Ended before it began (a connect or a bye right behind the one
		// that started it): nothing to set up.
		return
	}
	s.screen(func() { win.KeepDisplayOn(true) }) // on by the time the first picture is taken
	go s.setupDisplay()

	pc, err := s.newPeerConnection()
	if err != nil {
		s.log.Printf("webrtc: %v", err)
		s.CloseWith("webrtc: "+err.Error(), displayGrace)
		return
	}
	// CloseWith closes the connection from here on. One made as the session
	// ended nobody else would close: its ICE agent, relay allocations and
	// readers would run on until the host stops.
	s.mu.Lock()
	if s.closed() {
		s.mu.Unlock()
		_ = pc.Close()
		return
	}
	s.pc = pc
	s.mu.Unlock()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: h264Fmtp}, "video", "palmdesk")
	if err != nil {
		s.CloseWith("track: "+err.Error(), displayGrace)
		return
	}
	tr, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		s.CloseWith("transceiver: "+err.Error(), displayGrace)
		return
	}
	s.st.setTrack(capture.CodecH264, track)
	s.mu.Lock()
	s.vsender = tr.Sender()
	s.mu.Unlock()
	go s.readRTCP(tr.Sender())
	if s.opts.Audio {
		// The PC's sound, for a phone that asked for it (audio.go). In a
		// stream of its own: the phone plays the tracks of one stream in
		// step, and the picture would wait for the sound, which it buffers
		// longer.
		at, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "palmdesk-sound")
		if err == nil {
			var atr *webrtc.RTPTransceiver
			atr, err = pc.AddTransceiverFromTrack(at, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
			if err == nil {
				s.mu.Lock()
				s.atrack, s.audioOn = at, true
				s.mu.Unlock()
				go func(snd *webrtc.RTPSender) { // its reports are read and dropped
					buf := make([]byte, 1500)
					for {
						if _, _, err := snd.Read(buf); err != nil {
							return
						}
					}
				}(atr.Sender())
			}
		}
		if err != nil {
			s.log.Printf("sound: %v", err)
		}
	}
	ordered := true
	ctrl, err := pc.CreateDataChannel("ctrl", &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		s.CloseWith("datachannel: "+err.Error(), displayGrace)
		return
	}
	s.mu.Lock()
	s.ctrl = ctrl
	s.mu.Unlock()

	ctrl.OnOpen(func() {
		s.mu.Lock()
		s.lastCtrl = time.Now()
		s.mu.Unlock()
		if s.opts.V >= 7 {
			go s.watchAlive()
		}
		go func() {
			if !s.waitDisplay() {
				return
			}
			s.sendHello()
			s.notePath()
			go s.watchFocus()
			if s.opts.V >= 2 {
				go s.watchCursor()
			}
			if s.opts.V >= 5 {
				go s.watchClipboard()
			}
		}()
	})
	ctrl.OnMessage(func(m webrtc.DataChannelMessage) {
		defer s.survivePanic("control channel")
		s.onCtrl(m.Data)
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		defer s.survivePanic("data channel")
		if dc.Label() == "file" {
			s.fileChannel(dc)
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		b, _ := json.Marshal(c.ToJSON())
		s.sendSignal("candidate", string(b))
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		s.log.Printf("connection %s", st)
		switch st {
		case webrtc.PeerConnectionStateConnected:
			s.mu.Lock()
			s.connected = true
			s.tConnected = time.Since(s.t0)
			s.mu.Unlock()
			s.notePath()
			s.applyLive()
			go s.maybeReach()
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			go s.CloseWith("connection "+st.String(), displayGrace)
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err == nil {
		err = pc.SetLocalDescription(offer)
	}
	if err != nil {
		s.CloseWith("offer: "+err.Error(), displayGrace)
		return
	}
	s.sendSignal("offer", offer.SDP)

	go func() {
		select {
		case <-s.done:
		case <-time.After(45 * time.Second):
			s.mu.Lock()
			ok := s.connected
			s.mu.Unlock()
			if !ok {
				s.CloseWith("could not connect", displayGrace)
			}
		}
	}()
}

func (s *Session) setupDisplay() {
	w, h, scale := s.opts.W, s.opts.H, s.opts.Scale
	if scale == 0 {
		scale = 200
	}
	asked := rateFor(s.opts.FPS)
	mon, applied, hz, places, err := s.a.acquireDisplay(s, w, h, scale, asked, s.opts.Modes)
	if err == errSessionClosed {
		return // ended before the display was set up: it took none
	}
	if err != nil {
		s.log.Printf("display: %v", err)
		s.CloseWith("display: "+err.Error(), 0)
		return
	}
	s.mu.Lock()
	if s.closed() {
		// Ended while the display was set up, so CloseWith did not give it
		// back: given back here, as the end said (at once after "end", say).
		grace := s.closeGrace
		s.mu.Unlock()
		s.a.releaseDisplay(s, grace)
		return
	}
	s.mon, s.scale, s.places, s.leased, s.hz, s.askedHz = mon, applied, places, true, hz, asked
	s.tDisplay = time.Since(s.t0)
	s.mu.Unlock()
	s.st.nudge.setArea(int(mon.Rect.W()) * int(mon.Rect.H()))
	s.log.Printf("display %s %dx%d at (%d,%d), scale %d%%, %d Hz, ready in %v", mon.Device, mon.Rect.W(), mon.Rect.H(), mon.Rect.Left, mon.Rect.Top, applied, hz, s.tDisplay.Round(time.Millisecond))
	// Video starts now, while the connection is still being set up: from the
	// encoder the phone left running when it went away (the picture is
	// there at once), or from a new one.
	if sb := s.a.takeStandby(mon.Handle); sb != nil && !s.st.adopt(sb) {
		sb.stop()
	}
	s.st.run(kindNormal) // after a standby: takes over at its first keyframe
	s.mu.Lock()
	s.videoReady = true
	s.trialStartLocked()
	s.mu.Unlock()
	close(s.dispReady)
	s.applyLive()
}

func (s *Session) waitDisplay() bool {
	select {
	case <-s.dispReady:
		return true
	case <-s.done:
		return false
	}
}

// applyLive sends the picture while the phone is connected and the app is
// in front; otherwise it is kept ready.
func (s *Session) applyLive() {
	s.mu.Lock()
	ready, live, paused := s.videoReady, s.connected && !s.paused, s.paused
	s.mu.Unlock()
	switch {
	case !ready || s.closed():
	case live:
		// What was kept goes out in one go: loss reported right after it
		// says little about the line.
		s.mu.Lock()
		s.lossQuiet = time.Now().Add(lossSettle)
		rect := s.mon.Rect
		s.mu.Unlock()
		s.screen(func() {
			win.KeepDisplayOn(true) // a display that is off is composed four times a second
			win.NudgeAt(rect)
		})
		s.st.goLive()
	case paused:
		s.screen(func() {
			win.KeepDisplayOn(false)
			win.NudgeOff()
		})
		s.st.hold(kindStandby)
	}
	s.audioSync()
}

// screen runs fn, which turns on or off what the display does for the
// phone: Windows keeping it on, the nudge window (both for the whole PC).
// Only while the session runs, and is the agent's: CloseWith turns both
// off as the session ends (screenOff), under the same lock, and a call that
// comes after that (Run starting after the session was replaced, a display
// change or applyLive on their way as it ended) would turn the display on
// again with no session left to turn it off, or off under the next one.
func (s *Session) screen(fn func()) {
	s.a.screenMu.Lock()
	defer s.a.screenMu.Unlock()
	if !s.closed() && s.a.current(s) {
		fn()
	}
}

// screenOff turns off what the display does for the phone, as the session
// ends (see screen): for the agent's session, which a session is until its
// CloseWith has run (see startSession).
func (s *Session) screenOff() {
	s.a.screenMu.Lock()
	defer s.a.screenMu.Unlock()
	if s.a.current(s) {
		win.KeepDisplayOn(false)
		win.NudgeOff()
	}
}

func (s *Session) newPeerConnection() (*webrtc.PeerConnection, error) {
	m := &webrtc.MediaEngine{}
	// H.265 first, to a phone whose WebRTC receives it (protocol 6; an older
	// app's WebRTC lists H.265 when the phone has a decoder for it, but
	// cannot unpack it): it takes it (see codec.go).
	fb := []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "transport-cc"}}
	codecs := []webrtc.RTPCodecParameters{
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: h264Fmtp, RTCPFeedback: fb}, PayloadType: capture.PayloadType},
	}
	if s.opts.V >= 6 {
		codecs = append([]webrtc.RTPCodecParameters{
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000, SDPFmtpLine: h265Fmtp, RTCPFeedback: fb}, PayloadType: h265PayloadType},
		}, codecs...)
	}
	for _, c := range codecs {
		if err := m.RegisterCodec(c, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	if s.opts.Audio {
		opus := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1"}, PayloadType: capture.AudioPayloadType}
		if err := m.RegisterCodec(opus, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}
	if !s.a.St.Cfg.Smooth {
		// The phone is asked to show each frame as it arrives (stream.setPlayout).
		if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutURI}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if s.opts.V >= 7 {
		// The phone's pings say whether it is there (watchAlive). The
		// connection itself may fall silent for as long as a picture is kept
		// ready: a phone that freezes the app in the background and thaws it
		// later finds its session as it left it.
		se.SetICETimeouts(6*time.Second, standbyFor+time.Minute, 2*time.Second)
	} else {
		se.SetICETimeouts(6*time.Second, 25*time.Second, 2*time.Second)
	}
	// What the phone did not acknowledge is sent again at most this far
	// apart (the default grows to a minute, which a phone coming back from a
	// pause would have to wait out).
	se.SetSCTPRTOMax(2 * time.Second)
	// A direct path is taken the moment it works. (By default a path the
	// checks themselves discovered, such as a phone whose address arrives
	// after its first check, waits a whole second, and one through the
	// router's public address half a second; only the relay keeps its wait,
	// so a direct path still beats it.)
	se.SetPrflxAcceptanceMinWait(0)
	se.SetSrflxAcceptanceMinWait(0)
	s.a.mu.Lock()
	iface := s.a.iface
	s.a.mu.Unlock()
	if iface.Name != "" {
		se.SetInterfaceFilter(iface.Keep)
		if n := s.a.webrtcNet(iface); n != nil {
			se.SetNet(n)
		}
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	var servers []webrtc.ICEServer
	for _, x := range s.ice {
		servers = append(servers, webrtc.ICEServer{URLs: x.URLs, Username: x.Username, Credential: x.Credential})
	}
	return api.NewPeerConnection(webrtc.Configuration{ICEServers: servers, BundlePolicy: webrtc.BundlePolicyMaxBundle, RTCPMuxPolicy: webrtc.RTCPMuxPolicyRequire})
}

func (s *Session) sendSignal(kind, payload string) {
	sig, err := proto.Sign(s.a.St.Key, proto.SignalPayload(s.sid, kind, payload))
	if err != nil {
		return
	}
	d, _ := json.Marshal(proto.Signal{Kind: kind, Payload: payload, Sig: sig})
	if err := s.out(proto.Msg{T: proto.TSignal, Sid: s.sid, D: d}); err != nil {
		s.log.Printf("signal %s: %v", kind, err)
	}
}

// OnSignal handles an answer or ICE candidate from the phone, after checking
// the phone's signature. The server (or anyone on the local network) may
// send what it carried again: a second answer to the one offer is dropped
// (firstAnswer), and no more than a few candidates wait for the answer
// (holdCandidate).
func (s *Session) OnSignal(m proto.Msg) {
	var sg proto.Signal
	if m.Decode(&sg) != nil {
		return
	}
	if !proto.Verify(s.phonePub, proto.SignalPayload(s.sid, sg.Kind, sg.Payload), sg.Sig) {
		if ok, note := s.a.auth.gate.pass("signal:"+s.sid, time.Now()); ok {
			s.log.Printf("dropped %s with a bad signature%s", logSafe(sg.Kind, 16), note)
		}
		return
	}
	s.mu.Lock()
	pc := s.pc
	s.mu.Unlock()
	if pc == nil {
		return
	}
	switch sg.Kind {
	case "answer":
		if !s.firstAnswer(time.Now()) {
			return
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sg.Payload}); err != nil {
			s.log.Printf("answer: %v", err)
			go s.CloseWith("bad answer", displayGrace)
			return
		}
		s.mu.Lock()
		s.remoteSet = true
		pend := s.pending
		s.pending = nil
		sender := s.vsender
		s.mu.Unlock()
		for _, c := range pend {
			_ = pc.AddICECandidate(c)
		}
		if sender != nil {
			for _, e := range sender.GetParameters().HeaderExtensions {
				if e.URI == playoutURI && e.ID > 0 && e.ID < 15 {
					s.st.setPlayout(uint8(e.ID))
					s.log.Printf("video: the phone shows frames as they arrive (no playout delay)")
				}
			}
			s.chooseCodec(sender)
		}
	case "candidate":
		var c webrtc.ICECandidateInit
		if json.Unmarshal([]byte(sg.Payload), &c) != nil {
			return
		}
		if s.holdCandidate(c) {
			return
		}
		if err := pc.AddICECandidate(c); err != nil {
			s.log.Printf("candidate: %v", err)
		}
	}
}

// notePath logs the chosen network path and sets the video's ceiling for
// it (see bitrate.go).
func (s *Session) notePath() {
	s.mu.Lock()
	pc := s.pc
	s.mu.Unlock()
	if pc == nil || pc.SCTP() == nil {
		return
	}
	pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return
	}
	relay := pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay
	kind := pathInternet
	switch {
	case relay:
		kind = pathRelay
	case sameNetwork(pair.Local.Address, pair.Remote.Address):
		kind = pathLAN
	}
	s.mu.Lock()
	s.path = kind
	recalled, deaf, twice := 0, false, false
	if kind == pathInternet && s.lossCap == 0 && s.lossDeaf.IsZero() && !s.twice {
		if n, ok := recallLine(s.phoneID); ok {
			now := time.Now()
			s.lossDeaf, deaf = n.deaf, n.deaf.After(now)
			if n.ceiling > 0 {
				s.lossCap, s.lossAt, recalled = n.ceiling, now, n.ceiling
			}
			if n.twice.After(now) && s.twiceForced == 0 {
				s.twice, s.twiceUntil, twice = true, n.twice, true
			}
		}
	}
	restart := s.retargetLocked()
	steady := steadyFor(kind, s.via)
	if steady != s.steady {
		// The path is not what the way the phone asked suggested.
		s.steady = steady
		restart = restart || s.videoReady
	}
	br, video := s.bitrate, s.videoNameLocked()
	burstNote := ""
	if s.steady {
		burstNote = fmt.Sprintf(" (%d KB a picture at most)", br/60/8000)
	}
	s.mu.Unlock()
	s.st.setBitrate(br)
	s.st.setGentle(steady)
	if twice {
		s.st.setTwice(true)
		s.log.Printf("video: this phone's line was losing packets a little while ago: every packet goes out twice")
	}
	switch {
	case recalled > 0:
		s.log.Printf("video: this phone's line lost packets above %.0f Mbit/s a little while ago: starting there", float64(recalled)/1e6)
	case deaf:
		s.log.Printf("video: this phone's line lost packets a little while ago whatever was sent: loss is left alone")
	}
	s.log.Printf("path: local %s %s:%d ↔ remote %s %s:%d (relay=%v), %s: video up to %.0f Mbit/s%s, %s", pair.Local.Typ, pair.Local.Address, pair.Local.Port, pair.Remote.Typ, pair.Remote.Address, pair.Remote.Port, relay, kind, float64(br)/1e6, burstNote, video)
	if restart {
		s.restartEncoder()
	}
	s.sendCtrl(map[string]any{"t": "path", "relay": relay, "local": pair.Local.Typ.String(), "remote": pair.Remote.Typ.String()})
}

func (s *Session) readRTCP(sender *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		n, _, err := sender.Read(buf)
		if err != nil {
			return
		}
		pkts, err := rtcp.Unmarshal(buf[:n])
		if err != nil {
			continue
		}
		for _, p := range pkts {
			switch p := p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				s.onKeyframeRequest()
			case *rtcp.TransportLayerNack:
				n := 0
				for _, np := range p.Nacks {
					n += len(np.PacketList())
				}
				s.st.noteNacks(n)
			case *rtcp.ReceiverReport:
				for _, r := range p.Reports {
					s.st.notePhoneSeq(uint16(r.LastSequenceNumber))
					s.noteLoss(float64(r.FractionLost) / 256)
				}
			}
		}
	}
}

// onKeyframeRequest starts a fresh encoder (it begins with a keyframe, in
// about 0.4 s, and takes over without a gap) when the phone lost the
// picture and no keyframe went out recently or is on its way.
func (s *Session) onKeyframeRequest() {
	if !s.st.running() {
		// No encoder runs: they broke off and none came back, or one did not
		// start. However still the screen, the phone has not got it.
		s.mu.Lock()
		ok := s.videoReady && s.connected && !s.paused && !s.displayBusy && time.Since(s.lastRestart) > time.Second
		if ok {
			s.lastRestart = time.Now()
		}
		s.mu.Unlock()
		if ok {
			s.log.Printf("video: no encoder runs; one starts for the phone's key frame request")
			s.restartEncoder()
		}
		return
	}
	if s.st.idleFor() > keyAskQuiet && s.st.phoneHasNewest() {
		return // the screen was still and the phone has what was sent: nothing is lost (see keyAskQuiet)
	}
	_, _, lastKey := s.st.stats()
	// A keyframe is on its way without asking for one (see
	// stream.keyComing): an encoder is being started, or one started
	// moments ago (for loss, the path, the quality...) has yet to send its
	// first picture, which is one; or pictures were cut for a line that fell
	// behind, and the stream asks for one itself once the line has taken
	// what was left (keyDrain: one asked for now would only wait behind it).
	coming := s.st.keyComing()
	s.mu.Lock()
	if step := s.trialLocked(); step != "" {
		// The phone cannot decode what it got: one step down (codec.go).
		s.trialStartLocked()
		s.lastRestart = time.Now()
		now := s.videoNameLocked()
		s.mu.Unlock()
		s.log.Printf("video: the phone kept asking for key frames without losing packets: it cannot decode that, now %s", now)
		if err := rememberStep(step, s.phoneID); err != nil {
			s.log.Printf("video: %v", err)
		}
		s.restartEncoder()
		return
	}
	stale := !coming && time.Since(lastKey) > time.Second && time.Since(s.lastRestart) > 3*time.Second && s.videoReady
	if stale {
		s.lastRestart = time.Now()
	}
	s.mu.Unlock()
	if stale {
		s.restartEncoder()
	}
}

// sendCtrl sends v on the control channel. It fails when the channel is not
// open (not yet, or no more), and when sending fails, which is logged (see
// ctrlFailed); callers that care look at the error. Bulk senders use
// sendBulk (ctrlsend.go).
func (s *Session) sendCtrl(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		s.ctrlFailed(ctrlType(v), 0, err)
		return err
	}
	return s.sendCtrlRaw(ctrlType(v), b)
}

func (s *Session) sendHello() {
	s.mu.Lock()
	mon, scale, hz := s.mon, s.scale, s.hz
	s.mu.Unlock()
	m := map[string]any{"t": "hello", "name": s.a.St.Cfg.Name, "w": mon.Rect.W(), "h": mon.Rect.H(), "scale": scale, "v": ProtocolVersion, "hz": hz}
	if addr := s.a.lanAddr(); addr != "" {
		m["lan"] = addr
	}
	s.sendCtrl(m)
}

type ctrlMsg struct {
	T     string   `json:"t"`
	A     string   `json:"a,omitempty"`
	B     string   `json:"b,omitempty"`
	ID    int      `json:"id,omitempty"`
	X     *float64 `json:"x,omitempty"`
	Y     *float64 `json:"y,omitempty"`
	DX    float64  `json:"dx,omitempty"`
	DY    float64  `json:"dy,omitempty"`
	S     string   `json:"s,omitempty"`
	K     string   `json:"k,omitempty"`
	M     []string `json:"m,omitempty"`
	Keys  []string `json:"keys,omitempty"`
	Win   uint64   `json:"win,omitempty"`
	W     int      `json:"w,omitempty"`
	H     int      `json:"h,omitempty"`
	Scale int      `json:"scale,omitempty"`
	FPS   int      `json:"fps,omitempty"` // with "display": the most pictures a second the phone takes at that size
	TS    int64    `json:"ts,omitempty"`
	On    bool     `json:"on,omitempty"`
	L     []string `json:"l,omitempty"`   // "log": the phone's lines
	TCP   string   `json:"tcp,omitempty"` // "reach": what the phone saw
	UDP   string   `json:"udp,omitempty"`
	Net   string   `json:"net,omitempty"`
	// "clip": an app on the phone marked the copy private (a password
	// manager); it comes only when the user pastes (see phoneCopied).
	Private bool `json:"private,omitempty"`
	// "clip": how long before it went the phone copied it, in ms (cores
	// from 19 on; none for text shared to the phone, or from phones
	// before): see phoneCopied.
	Age *int64 `json:"age,omitempty"`
}

func val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// toPixel maps a 0..1 position on the phone's display to a desktop pixel.
func toPixel(r win.RECT, x, y float64) (int32, int32) {
	x = math.Max(0, math.Min(1, x))
	y = math.Max(0, math.Min(1, y))
	return r.Left + int32(math.Round(x*float64(r.W()-1))), r.Top + int32(math.Round(y*float64(r.H()-1)))
}

func (s *Session) touchDev() *win.Touch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.touch == nil && !s.closed() && s.mon.Handle != 0 {
		// Created on first use (touch mode, touch-drag scrolling, or a web
		// page scrolled with two fingers in mouse mode): a touch digitizer
		// changes how some apps lay themselves out (pages see a touch
		// screen), so a session that never needs one has none.
		t, err := win.NewTouch()
		if err != nil {
			s.log.Printf("touch: %v", err)
			return nil
		}
		t.SetRect(s.mon.Rect)
		s.touch = t
	}
	return s.touch
}

// wheelDev is the session's smooth wheel scroller, made on first use. Web
// pages it scrolls by touch, with the session's digitizer; while a touch
// drag carries the hidden pointer, its position is not reported.
func (s *Session) wheelDev() *wheelScroller {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wheel == nil {
		s.wheel = newWheelScroller(s.done, func() int {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.scale
		}, s.log.Printf, s.touchDev, func(on bool) {
			s.mu.Lock()
			s.panning = on
			s.panUntil = time.Now().Add(600 * time.Millisecond)
			s.mu.Unlock()
		})
		s.wheel.video = s.st.sent
		s.wheel.lost = s.st.lost
		s.wheel.home = s.pointerHome
		s.wheel.back = s.putBack
	}
	return s.wheel
}

// movePointer puts the pointer at a 0..1 position on the phone's display.
func (s *Session) movePointer(x, y float64) {
	s.mu.Lock()
	r := s.mon.Rect
	s.mu.Unlock()
	if r.W() <= 0 {
		return
	}
	px, py := toPixel(r, x, y)
	// A put back after a scroll (putBack) looks up where the phone has the
	// pointer and moves it there in one go, before this or after it.
	s.ptrMu.Lock()
	err := win.MouseMove(px, py)
	s.mu.Lock()
	s.lastMove, s.lastSet = time.Now(), [2]int32{px, py}
	s.mu.Unlock()
	s.ptrMu.Unlock()
	if err != nil {
		s.log.Printf("mouse: %v", err)
	}
}

// onCtrl takes a message from the phone, on the control channel's read
// loop, which nothing may hold up: the phone's input goes to the session's
// input worker, in order (see input.go); input that comes after the session
// ended is dropped.
func (s *Session) onCtrl(b []byte) {
	var m ctrlMsg
	if json.Unmarshal(b, &m) != nil {
		return
	}
	s.mu.Lock()
	s.lastCtrl = time.Now()
	s.mu.Unlock()
	if inputMsg(m.T) {
		if !s.closed() {
			s.queueInput(m)
		}
		return
	}
	s.handleCtrl(m)
}

// handleCtrl carries out a message from the phone: on the read loop, but
// for input (inputMsg), which the input worker carries out.
func (s *Session) handleCtrl(m ctrlMsg) {
	switch m.T {
	case "end":
		// The user ended the control on the phone (protocol 7: said here,
		// as the signaling link may be gone).
		go s.CloseWith("ended on phone", 0)
	case "log":
		// The phone's own account of its connection (protocol 8): why it
		// reconnected, what each step took. Only the phone knows, and it is
		// rarely on a cable.
		for _, l := range m.L {
			s.mu.Lock()
			s.phoneLines++
			ok := s.phoneLines <= phoneLogMax
			s.mu.Unlock()
			if !ok {
				break
			}
			s.log.Printf("phone: %s", logSafe(l, 240))
		}
	case "reach":
		s.mu.Lock()
		ch := s.reachCh
		s.mu.Unlock()
		if ch != nil {
			select {
			case ch <- reachReply{m.TCP, m.UDP, m.Net}:
			default:
			}
		}
	case "pt":
		// A quick touch that barely moved is a tap: it may ask for the keyboard.
		s.mu.Lock()
		px, py := toPixel(s.mon.Rect, val(m.X), val(m.Y))
		var tapAt *touchStart
		switch m.A {
		case "d":
			s.touchDown[m.ID] = touchStart{time.Now(), px, py}
		case "u":
			if st, ok := s.touchDown[m.ID]; ok && time.Since(st.at) < 350*time.Millisecond && abs32(px-st.x) < 24 && abs32(py-st.y) < 24 {
				tapAt = &st
			}
			delete(s.touchDown, m.ID)
		case "c":
			delete(s.touchDown, m.ID)
		}
		s.mu.Unlock()
		if t := s.touchDev(); t != nil {
			if err := t.Event(m.A, m.ID, val(m.X), val(m.Y)); err != nil {
				s.log.Printf("touch: %v", err)
			}
		}
		if tapAt != nil {
			s.noteClick(tapAt.x, tapAt.y, true)
		}
	case "sc":
		// Two-finger scrolling as a smooth wheel (see wheelScroller).
		s.wheelDev().event(m.A, m.DX, m.DY)
	case "sp":
		// Two-finger scrolling by touch: one touch contact dragged where the
		// pointer is, so apps scroll 1:1 with the fingers and glide on by
		// themselves.
		s.mu.Lock()
		s.panning = m.A == "d" || m.A == "m"
		s.panUntil = time.Now().Add(600 * time.Millisecond)
		s.mu.Unlock()
		if m.A == "d" {
			s.panDown(m.X, m.Y) // with pointer reports held back already (watchCursor)
		}
		if t := s.touchDev(); t != nil {
			if err := t.Event(m.A, panContact, val(m.X), val(m.Y)); err != nil {
				s.log.Printf("scroll: %v", err)
			}
		}
		if m.A == "u" || m.A == "c" {
			// Touch drags the hidden pointer along: put it back where the
			// phone has it (see putBack).
			s.putBack(s.pointerHome())
		}
	case "mv":
		s.movePointer(val(m.X), val(m.Y))
	case "mb":
		if m.B == "l" && m.A == "c" {
			// Only a plain left click can ask for the keyboard; drags and
			// right clicks never do.
			defer func() {
				s.mu.Lock()
				p := s.lastSet
				s.mu.Unlock()
				s.noteClick(p[0], p[1], false)
			}()
		}
		var move func()
		if m.X != nil && m.Y != nil {
			x, y := *m.X, *m.Y
			move = func() { s.movePointer(x, y) }
		}
		// A drag's modifier keys stay down until it is dropped; what an "u"
		// lost left down goes up before the pointer moves (see heldButtons).
		if err := s.buttons.event(m.A, m.B, m.M, move); err != nil {
			s.log.Printf("mouse button: %v", err)
		}
	case "wh":
		dy := int32(math.Max(-2400, math.Min(2400, math.Round(m.DY))))
		dx := int32(math.Max(-2400, math.Min(2400, math.Round(m.DX))))
		if err := win.MouseWheel(dy, dx); err != nil {
			s.log.Printf("wheel: %v", err)
		}
	case "text":
		if err := win.TypeOrPaste(m.S); err != nil {
			s.log.Printf("text: %v", err)
			s.textNotPasted(err) // the phone keeps no copy of it: it hears when it was lost
		}
	case "clip":
		// Copied on the phone (or shared to it): on the PC's clipboard too.
		s.phoneCopied(m.S, m.Private, m.Age)
	case "paste":
		s.pasteFromPhone()
	case "key":
		if err := win.PressKey(m.K, m.M...); err != nil {
			s.log.Printf("key: %v", err)
		}
	case "wins":
		go s.sendWindowsFull()
	case "focus":
		s.mu.Lock()
		mon, places := s.mon, s.places
		s.mu.Unlock()
		if places != nil {
			s.windowLeft("focus", m.Win, places.MoveToMonitor(m.Win, mon))
		}
	case "display":
		s.requestDisplay(m.W, m.H, m.Scale, m.FPS)
	case "ping":
		s.sendCtrl(map[string]any{"t": "pong", "ts": m.TS})
	case "apps":
		go s.sendApps()
	case "icons":
		go s.sendIcons(m.Keys)
	case "launch":
		go s.launch(m.S)
	case "winact":
		switch m.A {
		case "close":
			win.CloseWindow(m.Win)
		case "min":
			s.windowLeft("minimize", m.Win, win.MinimizeWindow(m.Win))
		}
		go func() { time.Sleep(500 * time.Millisecond); s.sendWindowsFull() }()
	case "scale":
		go s.setScale(m.Scale)
	case "quality":
		// The phone's pick; the ceiling also depends on the path.
		if m.W >= 1_000_000 && m.W <= maxBitrate {
			s.mu.Lock()
			s.chosen = m.W
			restart := s.retargetLocked()
			br := s.bitrate
			s.mu.Unlock()
			s.st.setBitrate(br)
			if restart {
				s.restartEncoder()
			}
		}
	case "audio":
		// The phone turned the PC's sound on or off.
		s.mu.Lock()
		s.audioOn = m.On
		s.mu.Unlock()
		s.audioSync()
	case "ime":
		// The phone's keyboard came up or went away (cores from 17 on say
		// so, and once when the control channel opens): the focused field
		// is looked at regularly only while it is up (see watchFocus).
		s.mu.Lock()
		s.imeKnown, s.imeOn = true, m.On
		s.mu.Unlock()
		if m.On {
			select {
			case s.imeKick <- struct{}{}:
			default:
			}
		}
	case "vis":
		// The app went to the background (or came back). Nothing is sent
		// while it is away, but an encoder keeps a picture ready, so coming
		// back shows it at once; after a few minutes that stops too.
		s.mu.Lock()
		changed := s.paused == m.On
		s.paused = !m.On
		if changed && !m.On {
			s.pausedAt = time.Now()
		}
		if changed && m.On {
			// The picture comes back with what was kept, in one go: reports
			// of loss right after it are about that, not about the line.
			s.lossQuiet = time.Now().Add(lossSettle)
		}
		if s.bgTimer != nil {
			s.bgTimer.Stop()
			s.bgTimer = nil
		}
		if !m.On {
			s.bgTimer = time.AfterFunc(standbyFor, func() {
				s.mu.Lock()
				still := s.paused
				s.mu.Unlock()
				if still && !s.closed() {
					s.log.Printf("video off (app in the background for %v)", standbyFor)
					s.st.idle()
				}
			})
		}
		s.mu.Unlock()
		if changed {
			if m.On {
				s.log.Printf("app back in front")
				// What the user copied on the PC meanwhile goes to the phone
				// now, not at the clipboard watcher's next look: so that it
				// is there before the phone, back in front, pushes a copy of
				// its own (a moment after it has the focus), and the phone
				// can weigh the two (see keepPCCopy for when they cross).
				s.kickClip()
			} else {
				s.log.Printf("app in the background")
			}
		}
		s.applyLive()
	}
}

// pushIcon sends an icon unasked (for apps older than protocol 2).
func (s *Session) pushIcon(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	if s.sentIcons == nil {
		s.sentIcons = map[string]bool{}
	}
	sent := s.sentIcons[key]
	s.sentIcons[key] = true
	s.mu.Unlock()
	if sent {
		return
	}
	if h, b, err := s.a.cat.Icon(key); err == nil {
		s.sendBulk(map[string]any{"t": "icon", "key": key, "h": h, "png": base64.StdEncoding.EncodeToString(b)})
	}
}

// sendIcons answers the phone's request for the icons it lacks, as the
// control channel takes them (see sendBulk).
func (s *Session) sendIcons(keys []string) {
	for i, k := range keys {
		if i >= 300 || s.closed() {
			return
		}
		m := map[string]any{"t": "icon", "key": k, "none": true}
		if h, b, err := s.a.cat.Icon(k); err == nil {
			m = map[string]any{"t": "icon", "key": k, "h": h, "png": base64.StdEncoding.EncodeToString(b)}
		}
		if s.sendBulk(m) != nil {
			return
		}
	}
}

func (s *Session) sendApps() {
	list := s.a.cat.List(2 * time.Minute)
	if s.sendBulk(map[string]any{"t": "apps", "list": list}) != nil || s.opts.V >= 2 {
		return
	}
	for _, a := range list {
		if s.closed() {
			return
		}
		s.pushIcon(a.Path)
	}
}

type windowCard struct {
	win.Window
	Here bool   `json:"here"`
	Icon string `json:"icon"`
	Hash string `json:"ih,omitempty"`
}

// sendWindowsFull sends the window list, then (for old apps) each app's
// icon, and a thumbnail of each window, as the control channel takes them
// (see sendBulk).
func (s *Session) sendWindowsFull() {
	mon := s.monitor()
	list := win.TopWindows()
	cards := make([]windowCard, 0, len(list))
	for _, w := range list {
		exe := win.WindowExePath(w.ID)
		cards = append(cards, windowCard{Window: w, Here: win.WindowMonitor(w.ID) == mon.Handle, Icon: exe, Hash: s.a.cat.knownHash(exe)})
	}
	if s.sendBulk(map[string]any{"t": "wins", "list": cards, "fg": win.ForegroundWindow()}) != nil {
		return
	}
	if s.opts.V < 2 {
		for _, c := range cards {
			s.pushIcon(c.Icon)
		}
	}
	// Thumbnails: the front window first, then the ones on the phone's
	// display, four at a time; one that looks as it did when it was last
	// sent in this session is not sent again (the phone keeps it).
	fg := win.ForegroundWindow()
	sort.SliceStable(cards, func(i, j int) bool {
		a, b := cards[i], cards[j]
		if (a.ID == fg) != (b.ID == fg) {
			return a.ID == fg
		}
		return a.Here && !b.Here
	})
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, c := range cards {
		if s.closed() {
			break
		}
		wg.Add(1)
		slots <- struct{}{}
		go func(id uint64) {
			defer func() { <-slots; wg.Done() }()
			b, err := win.WindowThumb(id, 360)
			if err != nil || s.closed() {
				return
			}
			sum := sha256.Sum256(b)
			s.mu.Lock()
			if s.thumbs == nil {
				s.thumbs = map[uint64][32]byte{}
			}
			same := s.thumbs[id] == sum
			s.thumbs[id] = sum
			s.mu.Unlock()
			if !same {
				s.sendBulk(map[string]any{"t": "thumb", "win": id, "jpg": base64.StdEncoding.EncodeToString(b)})
			}
		}(c.ID)
	}
	wg.Wait()
}

// launch opens an app and brings its window onto the phone's screen: a new
// one, or the one it brought to the front (an app that was open already,
// which most single-instance apps only bring to the front), preferring the
// program's own (see launchPick). With one that was there before brought
// over, it looks on for a new one while there is time: the one brought over
// may not have been the app's. A window that is not responding yet is
// tried again while there is time. The phone hears when it failed to open,
// when its window is not responding, and, of what Explorer took, when no
// window of it came and nothing says that it is there (see launchUnseen).
func (s *Session) launch(path string) {
	prog := launchProgram(path)
	before := map[uint64]bool{}
	open := false // the program had a window already (see launchUnseen)
	for _, w := range win.TopWindows() {
		before[w.ID] = true
		open = open || prog != "" && exeKey(w.Exe) == prog
	}
	fg0 := win.ForegroundWindow()
	fg0Prog := programOf(fg0)
	how, err := win.Launch(path)
	if how != "" {
		s.log.Printf("launch %s: %s", logSafe(path, 300), how)
	}
	if err != nil {
		s.log.Printf("launch %s: %v", logSafe(path, 300), err)
		s.sendCtrl(map[string]any{"t": "toast", "s": "打开失败"})
		return
	}
	start := time.Now()
	var hung uint64  // the window last left alone as not responding
	brought := false // one that was there before was brought over
	moved := false   // a window other than fg0 came to the front (see launchUnseen)
	picked := false  // launchPick took a window
	for time.Since(start) < launchFor && !s.closed() {
		time.Sleep(launchEvery)
		s.mu.Lock()
		phone := s.mon.Handle
		s.mu.Unlock()
		seen := launchSeen{
			wins:    win.TopWindows(),
			fg:      win.ForegroundWindow(),
			elapsed: time.Since(start),
			onPhone: func(id uint64) bool { return phone != 0 && win.WindowMonitor(id) == phone },
		}
		moved = moved || seen.fg != 0 && seen.fg != fg0
		id, isNew := launchPick(seen, before, fg0, prog, brought)
		if id == 0 {
			continue
		}
		picked = true
		if isNew {
			time.Sleep(launchShape)
		}
		s.mu.Lock()
		mon, places := s.mon, s.places
		s.mu.Unlock()
		if places == nil || s.closed() {
			return
		}
		switch err := places.MoveToMonitor(id, mon); {
		case err == nil && isNew:
			return
		case err == nil:
			brought, hung = true, 0 // a new one may come yet (see launchPick)
		case errors.Is(err, win.ErrWindowHung):
			hung = id // again on the next look
		default:
			hung = 0 // gone (a splash screen): another may come
		}
	}
	switch {
	case s.closed():
	case hung != 0:
		s.windowLeft("launch", hung, win.ErrWindowHung)
	case !brought:
		tell := launchUnseen(win.ByExplorer(how), moved, picked, open, fg0, fg0Prog, prog)
		told := ""
		if tell {
			told = "; the phone is told"
		}
		s.log.Printf("launch %s: no window of it to bring over within %v%s", logSafe(path, 300), launchFor, told)
		if tell {
			s.sendCtrl(map[string]any{"t": "toast", "s": launchUnseenToast})
		}
	}
}

// launchUnseenToast is what the phone shows when no new window came of what
// it launched (see launchUnseen). It names no cause for sure: there are
// several, and the PC does not know which. That it is open already is one:
// launchUnseen cannot tell that of a program started through a launcher
// (see open there).
const launchUnseenToast = "没看到它的新窗口：它也许已经开着，或在电脑上等确认，或者没有窗口"

// launchUnseen reports whether the phone is to hear that no window came of
// what it launched, when launch brought none over. Only when Explorer took
// it (byExplorer, see win.ByExplorer): whether it opened is not known
// then, and it may be waiting on the PC (for consent on the secure
// desktop, which the phone does not show, or for SmartScreen), or have
// ended at once. And only when nothing says that it is there after all:
//   - moved: a window other than fg0 came to the front meanwhile (none in
//     front, as while Windows asks for consent on the secure desktop, does
//     not count): the app's own maybe, open before, which launchPick leaves
//     alone on the phone's screen; or the user went on with another;
//   - picked: launchPick took a window, gone before it could be brought
//     over (a splash screen);
//   - open: the program (prog, see launchProgram) had a window before the
//     launch. Launched again, a program that runs one instance only has
//     that window come to the front, which Windows may keep it from (its
//     taskbar button flashes instead), and launchPick leaves that window
//     alone (it cannot tell it from another instance's). Not so of a
//     program that its shortcut starts through a launcher (Update.exe of
//     an app that Squirrel installed, as Discord): prog is the launcher,
//     the windows are the program's, and one open already is not told from
//     one that did not open, which the toast allows for;
//   - fg0, the window in front at the launch, is of the program launched
//     (fg0Prog is prog, see programOf): it was open, in a window that
//     TopWindows may not list (a dialog of the program's, say), which comes
//     to the front where it is, and nothing moves. With the program not
//     known (a web link, a document, an app known by an app ID), any window
//     in front may be its: a link opens in the browser in front, without a
//     new window.
//
// The phone still hears it of a program with no window at all (one that
// sits in the taskbar's corner), which the toast allows for.
func launchUnseen(byExplorer, moved, picked, open bool, fg0 uint64, fg0Prog, prog string) bool {
	switch {
	case !byExplorer || moved || picked || open:
		return false
	case prog == "":
		return fg0 == 0
	}
	return fg0Prog != prog
}

// programOf is the program of window id, named as launchProgram names
// programs; "" when not known.
func programOf(id uint64) string { return programAt(win.WindowExePath(id)) }

// programAt is the program whose file is at path (as Windows has a
// process's), named as launchProgram names programs; "" for no path.
func programAt(path string) string {
	if path == "" {
		return ""
	}
	return exeKey(path[strings.LastIndexAny(path, `\/`)+1:])
}

func (s *Session) setScale(v int) {
	s.mu.Lock()
	dev := s.mon.Device
	s.mu.Unlock()
	if dev == "" || v < 100 || v > 500 {
		return
	}
	applied, err := win.SetScale(dev, v)
	if err != nil {
		s.log.Printf("scale: %v", err)
		return
	}
	s.mu.Lock()
	s.scale = applied
	s.mu.Unlock()
	s.a.noteScale(applied)
	s.log.Printf("scale now %d%%", applied)
	s.sendHello()
}

// clickOnField reports whether a click landed where typing goes: inside the
// focused text field; for an editor whose focus is a tiny hidden box at its
// caret (VS Code), on the caret's line. Terminals: see clickOnTermInput.
func clickOnField(c clickMark, f win.FocusInfo, sysCaret win.RECT, hasSysCaret bool) bool {
	caret, hasCaret := f.Caret, f.HasCaret
	if !hasCaret && hasSysCaret && sysCaret.Bottom > sysCaret.Top {
		caret, hasCaret = sysCaret, true
	}
	lineH := int32(16)
	if hasCaret {
		lineH = min(max(caret.H(), 10), 80)
	}
	r := f.Rect
	if r.W() >= 24 && r.H() >= 12 {
		const pad = 4
		return c.x >= r.Left-pad && c.x < r.Right+pad && c.y >= r.Top-pad && c.y < r.Bottom+pad
	}
	if !hasCaret {
		return false
	}
	cy := (caret.Top + caret.Bottom) / 2
	return abs32(c.y-cy) <= lineH
}

// clickOnTermInput reports whether a click in the focused terminal landed
// on its input (see termInputAt), reading its screen, and why.
func clickOnTermInput(c clickMark) (bool, string) {
	rows, caret, hasCaret := win.FocusedTermRows()
	if len(rows) == 0 {
		return false, "the terminal's text cannot be read"
	}
	texts := make([]string, len(rows))
	r, cr := -1, -1
	cy := (caret.Top + caret.Bottom) / 2
	for i, row := range rows {
		texts[i] = row.Text
		rr := row.Rect
		if c.y >= rr.Top && c.y < rr.Bottom && c.x >= rr.Left-8 && c.x < rr.Right+8 {
			r = i
		}
		if hasCaret && cy >= rr.Top && cy < rr.Bottom {
			cr = i
		}
	}
	ok, why := termInputAt(texts, r, cr, c.touch)
	return ok, fmt.Sprintf("row %d: %s", r, why)
}

// watchFocus tells the phone where the PC's text field is, so the picture
// can slide up above the phone's keyboard, and asks for the keyboard
// ("ask") only right after a click that landed on a text field (see
// clickOnField and clickWindow). Each click asks at most once.
//
// The focused field is looked at right after a click, and every 300 ms
// while the phone's keyboard is up (where the field is, whether it is a
// password, and that the keyboard can go when the field is gone). A phone
// that does not say whether its keyboard is up (cores before 17) has it
// looked at all the time, as before: that kept UI Automation busy for as
// long as a phone watched, and Chrome keeps its accessibility support on
// (and is slower for it) while something asks.
func (s *Session) watchFocus() {
	var last string
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			// Nothing for a phone whose app is in the background: what the
			// PC says then may sit unacknowledged for minutes (the phone may
			// have frozen the app), holding up everything said after it.
			if !s.isPaused() && s.focusWanted() {
				s.checkFocus(&last)
			}
		case <-s.imeKick:
			s.checkFocus(&last)
		case <-s.focusKick:
			// Look a few times while the app reacts to the click.
			s.mu.Lock()
			at := s.click.at
			s.mu.Unlock()
			// (The last look comes after the click's time is up: it is the
			// one that says in the log why a click in a terminal did not ask.)
			for _, d := range []time.Duration{50, 120, 220, 360, clickWindow/time.Millisecond + 60} {
				if w := time.Until(at.Add(d * time.Millisecond)); w > 0 {
					select {
					case <-time.After(w):
					case <-s.done:
						return
					}
				}
				if s.checkFocus(&last) || !s.clickLive() {
					break
				}
			}
		}
	}
}

// focusWanted reports whether the focused field is to be looked at now
// without a click: the phone's keyboard is up, or the phone does not say.
func (s *Session) focusWanted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.imeKnown || s.imeOn
}

func (s *Session) clickLive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.click.live && time.Since(s.click.at) <= clickWindow
}

// checkFocus looks at the focused element once and tells the phone about
// it when something changed; it reports whether it asked for the keyboard.
func (s *Session) checkFocus(last *string) bool {
	f, ok := win.FocusedElement()
	if !ok {
		return false
	}
	s.mu.Lock()
	mon := s.mon
	click := s.click
	if click.live && time.Since(click.at) > clickWindow {
		s.click.live = false
		click.live = false
		if click.why != "" {
			s.log.Printf("keyboard: not asked for a click at (%d,%d) in a terminal, %s", click.x, click.y, click.why)
		}
	}
	s.mu.Unlock()
	inside := f.Rect.Left < mon.Rect.Right && f.Rect.Right > mon.Rect.Left && f.Rect.Top < mon.Rect.Bottom && f.Rect.Bottom > mon.Rect.Top
	show := f.Editable && inside
	sysCaret, hasSysCaret := win.CaretRect()
	// Where typing happens, for sliding the picture: a terminal's bottom
	// (its cursor jumps around while programs redraw), else the caret.
	// Classic apps have a system caret; modern ones tell UI Automation.
	at := f.Rect
	if show {
		switch {
		case f.Terminal:
			at = f.Window
		case hasSysCaret && sysCaret.Top >= mon.Rect.Top && sysCaret.Bottom <= mon.Rect.Bottom:
			at = sysCaret
		case f.HasCaret && f.Caret.Top >= mon.Rect.Top && f.Caret.Bottom <= mon.Rect.Bottom:
			at = f.Caret
		}
	}
	ask := false
	if show && click.live {
		why := "a text field"
		if f.Terminal {
			ask, why = clickOnTermInput(click)
		} else {
			ask = clickOnField(click, f, sysCaret, hasSysCaret)
		}
		s.mu.Lock()
		if s.click.at == click.at {
			if ask {
				s.click.live, s.click.why = false, ""
			} else if f.Terminal {
				s.click.why = why
			}
		}
		s.mu.Unlock()
		if ask {
			s.log.Printf("keyboard: asked by a click at (%d,%d) on %s", click.x, click.y, why)
		}
	}
	// Only line-sized moves matter: typing along a line sends nothing.
	q := func(v int32) int32 { return v / 16 }
	key := fmt.Sprint(show, f.Password, f.Terminal, q(at.Top), q(at.Bottom))
	if key == *last && !ask {
		return false
	}
	*last = key
	msg := map[string]any{"t": "kbd", "show": show, "ask": ask, "tap": ask}
	if show && mon.Rect.W() > 0 && mon.Rect.H() > 0 {
		fw, fh := float64(mon.Rect.W()), float64(mon.Rect.H())
		msg["x"] = float64(at.Left-mon.Rect.Left) / fw
		msg["y"] = float64(at.Top-mon.Rect.Top) / fh
		msg["w"] = float64(at.W()) / fw
		msg["h"] = float64(at.H()) / fh
		msg["password"] = f.Password
		msg["term"] = f.Terminal
	}
	s.sendCtrl(msg)
	return ask
}

// watchCursor tells the phone the pointer's shape, and where it is when
// something other than the phone moved it (an app, or a mouse on the PC).
func (s *Session) watchCursor() {
	t := time.NewTicker(33 * time.Millisecond)
	defer t.Stop()
	first := true
	var shape string
	var visible bool
	var reported [2]int32
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		if s.isPaused() {
			continue // see watchFocus
		}
		k, v, x, y := win.Cursor()
		if first || k != shape || v != visible {
			shape, visible = k, v
			s.sendCtrl(map[string]any{"t": "cur", "k": k, "v": v})
		}
		s.mu.Lock()
		r := s.mon.Rect
		recent := time.Since(s.lastMove) < 400*time.Millisecond || s.panning || time.Now().Before(s.panUntil)
		set := s.lastSet
		s.mu.Unlock()
		moved := abs32(x-set[0]) > 2 || abs32(y-set[1]) > 2
		if first || (!recent && moved && [2]int32{x, y} != reported) {
			reported = [2]int32{x, y}
			s.mu.Lock()
			s.lastSet = reported
			s.mu.Unlock()
			if r.W() > 1 && r.H() > 1 && x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom {
				s.sendCtrl(map[string]any{"t": "cur", "x": float64(x-r.Left) / float64(r.W()-1), "y": float64(y-r.Top) / float64(r.H()-1)})
			}
		}
		first = false
	}
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// requestDisplay takes the screen size the phone asks for. A phone that
// folds or turns passes through sizes it does not stay at, and each change
// costs a display mode switch and a new encoder: requests are applied one
// at a time, the newest only, after a moment in which no newer one came.
func (s *Session) requestDisplay(w, h, scale, fps int) {
	s.mu.Lock()
	s.wantDisplay = &[4]int{w, h, scale, fps}
	busy := s.displayBusy
	s.displayBusy = true
	s.mu.Unlock()
	if busy {
		return
	}
	go func() {
		// Not before the display the session began with is set up: a change
		// made meanwhile was undone by that (setupDisplay asks for the size
		// the phone connected with), and only from then on is the display
		// the session's to give back as it ends (leased).
		s.waitDisplay()
		for {
			s.mu.Lock()
			want := s.wantDisplay
			if want == nil {
				s.displayBusy = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			select {
			case <-time.After(150 * time.Millisecond):
			case <-s.done:
			}
			s.mu.Lock()
			if s.wantDisplay != want {
				s.mu.Unlock()
				continue // a newer size came meanwhile
			}
			s.wantDisplay = nil
			s.mu.Unlock()
			if s.closed() {
				continue
			}
			s.reconfigure(want[0], want[1], want[2], want[3])
		}
	}()
}

// watchAlive ends a session whose phone has gone without a word (protocol
// 7, where a session no longer ends with its signaling link). The app pings
// every two seconds while it runs. In the background a phone may freeze the
// app, pings and all, and thaw it minutes later with the connection as it
// was: a session whose app is in the background waits as long as a picture
// is kept ready for it.
func (s *Session) watchAlive() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.mu.Lock()
		quiet, paused, away := time.Since(s.lastCtrl), s.paused, time.Since(s.pausedAt)
		s.mu.Unlock()
		switch {
		case quiet <= ctrlSilence:
		case !paused:
			s.CloseWith("phone silent", displayGrace)
			return
		case away > standbyFor:
			s.CloseWith("phone away", displayGrace)
			return
		}
	}
}

// signalingLost hears that the phone's signaling link is gone: its
// connection to the server, or the direct link. That used to end the
// session, though the connection that carries the picture and the input is
// another one and may be fine (the server is far away, and a phone that
// freezes the app in the background cuts the link while the rest survives).
// A connected phone that speaks protocol 7 keeps its session; watchAlive
// ends it if the phone really is gone.
func (s *Session) signalingLost(link string) {
	s.mu.Lock()
	keep := s.opts.V >= 7 && s.connected
	s.mu.Unlock()
	if !keep || s.closed() {
		s.CloseWith("phone left", displayGrace)
		return
	}
	s.log.Printf("%s is gone; the session goes on", link)
}

// reconfigure follows the phone when it rotates or unfolds, or asks for
// another number of pictures a second.
func (s *Session) reconfigure(w, h, scale, fps int) {
	asked := rateFor(fps)
	s.mu.Lock()
	if scale == 0 {
		scale = s.scale
	}
	sameRate := rateServes(s.askedHz, s.hz, asked)
	s.mu.Unlock()
	if cur := s.monitor(); int(cur.Rect.W()) == w && int(cur.Rect.H()) == h && sameRate {
		// The size it has already (the phone went there and back): only the
		// scaling may differ.
		s.mu.Lock()
		same := scale == s.scale
		s.mu.Unlock()
		if !same {
			s.setScale(scale)
		} else {
			// Nothing differs: the phone asks for the picture afresh ("刷新画面"),
			// which a fresh encoder's keyframe gives it (in about 0.4 s,
			// without a gap).
			s.restartEncoder()
			s.sendHello()
		}
		return
	}
	s.st.idle()
	old := s.monitor()
	var here []uint64
	for _, wnd := range win.TopWindows() {
		if win.WindowMonitor(wnd.ID) == old.Handle {
			here = append(here, wnd.ID)
		}
	}
	mon, applied, hz, places, err := s.a.acquireDisplay(s, w, h, scale, asked, s.opts.Modes)
	if err == errSessionClosed {
		return // ended meanwhile: CloseWith gives the display back as it is
	}
	if err != nil {
		s.log.Printf("display change: %v", err)
		s.CloseWith("display: "+err.Error(), 0)
		return
	}
	s.mu.Lock()
	if s.closed() {
		// Ended while the display changed: CloseWith gives it back as it is
		// now (the session's still, leased), and no window is moved onto it.
		s.mu.Unlock()
		return
	}
	s.mon, s.scale, s.places, s.hz, s.askedHz = mon, applied, places, hz, asked
	t := s.touch
	s.mu.Unlock()
	if t != nil {
		t.SetRect(mon.Rect)
	}
	if mon.Handle != old.Handle {
		for i := len(here) - 1; i >= 0; i-- {
			places.MoveToMonitor(here[i], mon)
		}
	}
	s.log.Printf("display now %dx%d, scale %d%%, %d Hz", mon.Rect.W(), mon.Rect.H(), applied, hz)
	s.st.nudge.setArea(int(mon.Rect.W()) * int(mon.Rect.H()))
	s.mu.Lock()
	s.lossQuiet = time.Now().Add(lossSettle)
	watching := s.connected && !s.paused
	s.mu.Unlock()
	if watching {
		s.screen(func() { win.NudgeAt(mon.Rect) })
	}
	s.st.restart()
	s.sendHello()
}

// CloseWith ends the session: stops streaming and hands the display back.
// With grace > 0 the display stays as it is for that long, with an encoder
// keeping a picture ready, so the same phone can come back without a
// display change and see its screen at once.
func (s *Session) CloseWith(reason string, grace time.Duration) {
	s.once.Do(func() {
		s.mu.Lock()
		s.closeGrace = grace // read once the session is seen ended (see setupDisplay)
		s.mu.Unlock()
		close(s.done)
		s.releaseInput()
		s.audioSync() // stops the sound
		s.screenOff()
		v := s.videoStats()
		nudged := ""
		if v.Nudges > 0 {
			nudged = fmt.Sprintf("; %d nudges brought %d frames with nothing new, %.2f MB", v.Nudges, v.NudgeFrames, float64(v.NudgeBytes)/1e6)
		}
		s.log.Printf("ending (%s): %d frames, %.1f MB sent%s", reason, v.Frames, float64(v.Bytes)/1e6, nudged)
		s.mu.Lock()
		pc, t, leased, mon, br, high, codec, steady, hz := s.pc, s.touch, s.leased, s.mon, s.bitrate, s.high, s.codec, s.steady, s.hz
		s.touch, s.leased = nil, false
		if s.bgTimer != nil {
			s.bgTimer.Stop()
			s.bgTimer = nil
		}
		// The phone's text that could not go on the clipboard, a password
		// maybe, is not kept past the session (nor is any after it, once
		// done is closed: see keepUnputLocked).
		s.unput = nil
		if s.unputTimer != nil {
			s.unputTimer.Stop()
		}
		s.mu.Unlock()
		s.st.stop()
		if t != nil {
			t.Close()
		}
		if leased {
			kept := s.a.releaseDisplay(s, grace)
			if kept && mon.Handle != 0 {
				s.a.startStandby(mon, br, high, codec, steady, hz)
			}
		}
		if pc != nil {
			_ = pc.Close()
		}
		_ = s.out(proto.Msg{T: proto.TBye, Sid: s.sid, Err: reason})
		s.a.clearSession(s)
	})
}

// TestLoss throws away a share of the session's video packets for a while
// (each copy by itself), to try out a line that loses packets; twice: "on"
// sends every packet twice whatever the phone reports, "off" never, "auto"
// leaves it to the reports.
func (s *Session) TestLoss(share float64, twice string, d time.Duration) {
	s.mu.Lock()
	switch twice {
	case "on":
		s.twiceForced, s.twice = 1, true
	case "off":
		s.twiceForced, s.twice = -1, false
	default:
		s.twiceForced = 0
	}
	on := s.twice
	s.mu.Unlock()
	s.st.setTwice(on)
	s.st.setDrop(share)
	s.log.Printf("test: %.0f%% of the video packets are thrown away for %v; every packet twice: %s", share*100, d, twice)
	time.AfterFunc(d, func() {
		s.mu.Lock()
		s.twiceForced = 0
		s.mu.Unlock()
		s.st.setDrop(0)
		s.log.Printf("test: packets are no longer thrown away")
	})
}
