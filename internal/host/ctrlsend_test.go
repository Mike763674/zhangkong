//go:build windows

package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v4"

	"palmdesk/internal/win"
)

func TestCtrlLimitOf(t *testing.T) {
	for _, c := range []struct {
		most uint32
		want int
	}{
		{0, 65535 - 2047},                   // said nothing: WebRTC's 64 KiB
		{65535, 65535 - 2047},               // the same, said
		{262144, 262144 - 8192},             // Android's WebRTC
		{1073741823, 1073741823 - 33554431}, // pion's
		{1000, 1000 - 31},                   // never less than nothing
		{1 << 31, 1<<31 - 1<<26},            // no overflow
		{1<<32 - 1, 1<<32 - 1<<27},
	} {
		if got := ctrlLimitOf(c.most); got != c.want || got <= 0 {
			t.Errorf("ctrlLimitOf(%d) = %d, want %d", c.most, got, c.want)
		}
	}
	if got := ctrlLimit(nil); got != ctrlLimitOf(0) {
		t.Errorf("ctrlLimit(nil) = %d", got)
	}
}

// fakeChannel is a data channel's buffered amount and state, for waitRoom.
type fakeChannel struct {
	amount atomic.Uint64
	closed atomic.Bool
}

func (f *fakeChannel) BufferedAmount() uint64 { return f.amount.Load() }

func (f *fakeChannel) ReadyState() webrtc.DataChannelState {
	if f.closed.Load() {
		return webrtc.DataChannelStateClosed
	}
	return webrtc.DataChannelStateOpen
}

// setRecheck has waitRoom look again by itself every d for the rest of the
// test.
func setRecheck(t *testing.T, d time.Duration) {
	was := roomRecheck
	roomRecheck = d
	t.Cleanup(func() { roomRecheck = was })
}

var errStuck = errors.New("still waiting after 5 s")

// A bulk sender waits while too much waits on the channel: until word comes
// that it fell (or, should that be missed, until it looks again by itself),
// and no longer than the session or the channel lasts.
func TestWaitRoom(t *testing.T) {
	const high = 64 << 10
	run := func(amount uint64, closed bool, act func(f *fakeChannel, low chan struct{}, done chan struct{})) (error, time.Duration) {
		f := &fakeChannel{}
		f.amount.Store(amount)
		f.closed.Store(closed)
		low, done := make(chan struct{}, 1), make(chan struct{})
		if act != nil {
			go act(f, low, done)
		}
		t0 := time.Now()
		res := make(chan error, 1)
		go func() { res <- waitRoom(f, low, done, high) }()
		select {
		case err := <-res:
			return err, time.Since(t0)
		case <-time.After(5 * time.Second):
			return errStuck, time.Since(t0)
		}
	}
	later := func(d time.Duration, do func()) { time.Sleep(d); do() }

	// Only word that it fell wakes it (or the session's or the channel's end).
	setRecheck(t, time.Hour)
	if err, _ := run(high, false, nil); err != nil {
		t.Errorf("room already: %v", err)
	}
	if err, _ := run(100<<10, false, func(f *fakeChannel, low, _ chan struct{}) {
		later(20*time.Millisecond, func() { f.amount.Store(20 << 10); low <- struct{}{} })
	}); err != nil {
		t.Errorf("woken when it fell: %v", err)
	}
	if err, took := run(100<<10, false, func(f *fakeChannel, low, _ chan struct{}) {
		low <- struct{}{} // stale: it is still high
		later(50*time.Millisecond, func() { f.amount.Store(0); low <- struct{}{} })
	}); err != nil || took < 40*time.Millisecond {
		t.Errorf("after a stale word: %v after %v", err, took)
	}
	if err, _ := run(100<<10, false, func(_ *fakeChannel, _, done chan struct{}) {
		later(20*time.Millisecond, func() { close(done) })
	}); !errors.Is(err, errCtrlClosed) {
		t.Errorf("session ended: %v", err)
	}
	if err, _ := run(100<<10, true, nil); !errors.Is(err, errCtrlClosed) {
		t.Errorf("channel closed before: %v", err)
	}
	f := &fakeChannel{}
	done := make(chan struct{})
	close(done)
	if err := waitRoom(f, nil, done, high); !errors.Is(err, errCtrlClosed) {
		t.Errorf("session ended before, with room: %v", err)
	}

	// No word comes: it looks again by itself.
	setRecheck(t, 20*time.Millisecond)
	if err, took := run(100<<10, false, func(f *fakeChannel, _, _ chan struct{}) {
		later(30*time.Millisecond, func() { f.amount.Store(20 << 10) })
	}); err != nil || took < 25*time.Millisecond {
		t.Errorf("word of it missed: %v after %v", err, took)
	}
	if err, _ := run(100<<10, false, func(f *fakeChannel, _, _ chan struct{}) {
		later(30*time.Millisecond, func() { f.closed.Store(true) })
	}); !errors.Is(err, errCtrlClosed) {
		t.Errorf("channel closed: %v", err)
	}
}

// pair is a PC's and a phone's WebRTC connected in memory (pion's virtual
// network), the PC's control channel open, and what arrives on the phone's.
type pair struct {
	host, phone *webrtc.PeerConnection
	ctrl        *webrtc.DataChannel
	got         chan []byte
}

// newPair connects a PC to a phone whose WebRTC takes messages of up to
// phoneMax bytes and whose line takes rate bits a second (0: no limit).
func newPair(t *testing.T, phoneMax uint32, rate int) *pair {
	t.Helper()
	lf := logging.NewDefaultLoggerFactory()
	lf.DefaultLogLevel = logging.LogLevelDisabled
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "10.0.0.0/24", QueueSize: 100000, LoggerFactory: lf})
	if err != nil {
		t.Fatal(err)
	}
	hostNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	phoneNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.0.0.2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(hostNet); err != nil {
		t.Fatal(err)
	}
	var phoneNIC vnet.NIC = phoneNet
	if rate > 0 {
		// What reaches the phone comes at rate, queued (not lost) before.
		q, err := vnet.NewQueue(phoneNet, vnet.NewTBFQueue(rate, 16*1500, 8<<20))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = q.Close() })
		phoneNIC = q
	}
	if err := wan.AddNet(phoneNIC); err != nil {
		t.Fatal(err)
	}
	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })

	api := func(n *vnet.Net, most uint32) *webrtc.API {
		se := webrtc.SettingEngine{LoggerFactory: lf}
		se.SetNet(n)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
		se.SetICETimeouts(5*time.Second, 10*time.Second, time.Second)
		if most > 0 {
			se.SetSCTPMaxMessageSize(most)
		}
		return webrtc.NewAPI(webrtc.WithSettingEngine(se))
	}
	host, err := api(hostNet, 0).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	phone, err := api(phoneNet, phoneMax).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = phone.Close() })

	p := &pair{host: host, phone: phone, got: make(chan []byte, 1000)}
	ordered := true
	p.ctrl, err = host.CreateDataChannel("ctrl", &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{})
	p.ctrl.OnOpen(func() { close(opened) })
	phone.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnMessage(func(m webrtc.DataChannelMessage) { p.got <- m.Data })
	})

	offer, err := host.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(host)
	if err := host.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	if err := phone.SetRemoteDescription(*host.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := phone.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered = webrtc.GatheringCompletePromise(phone)
	if err := phone.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	if err := host.SetRemoteDescription(*phone.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the control channel did not open")
	}
	return p
}

// session is a session on the PC's end of p, for what sends on the
// control channel.
func (p *pair) session() *Session {
	return &Session{log: log.New(io.Discard, "", 0), done: make(chan struct{}), pc: p.host, ctrl: p.ctrl}
}

// next is the type and text of the next message on the phone's end, or
// "" when none comes within wait.
func (p *pair) next(t *testing.T, wait time.Duration) (typ, text string) {
	t.Helper()
	m := p.nextMsg(t, wait)
	return m.T, m.S
}

// phoneMsg is what the tests look at of a message on the phone's end.
type phoneMsg struct {
	T, S  string
	Empty bool
	Age   int64
	Clip  bool
}

func (p *pair) nextMsg(t *testing.T, wait time.Duration) (m phoneMsg) {
	t.Helper()
	select {
	case b := <-p.got:
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%.80q: %v", b, err)
		}
	case <-time.After(wait):
	}
	return m
}

// A copy on the PC reaches the phone when its message fits what the
// phone's WebRTC takes, to the byte, with any age; one that does not fit
// makes no "clip" (which WebRTC would refuse, or the phone's drop the
// channel for), but "pcclip" and a toast of the clipboard's, once. The
// phone hears how long ago it was copied, as of when the message goes. Of
// a copy found on the PC before what the phone sent went on the clipboard
// there, the phone hears nothing: what it sent is newer.
func TestPCCopiedToAPhone(t *testing.T) {
	p := newPair(t, 262144, 0)
	s := p.session()
	limit := ctrlLimit(p.host)
	if limit != 262144-8192 {
		t.Fatalf("ctrlLimit = %d, want %d (the phone takes 262144)", limit, 262144-8192)
	}
	wantNothing := func(why string) {
		t.Helper()
		if typ, _ := p.next(t, 150*time.Millisecond); typ != "" {
			t.Fatalf("%s: %q came", why, typ)
		}
	}
	// copiedAgo is watchClipboard finding a change of kind made ago.
	copiedAgo := func(kind win.ClipKind, text string, ago time.Duration) {
		s.pcCopied(pcCopy{kind: kind, text: text, at: time.Now().Add(-ago)}, s.clipMarkNow())
	}
	copied := func(kind win.ClipKind, text string) { copiedAgo(kind, text, 0) }
	// wantClipAged: a "clip" of want comes, copied from least to most ms ago.
	wantClipAged := func(why, want string, least, most int64) {
		t.Helper()
		m := p.nextMsg(t, 5*time.Second)
		if m.T != "clip" || m.S != want {
			t.Fatalf("%s: %q of %d bytes came, want clip of %d", why, m.T, len(m.S), len(want))
		}
		if m.Age < least || m.Age > most {
			t.Fatalf("%s: copied %d ms ago, want %d to %d", why, m.Age, least, most)
		}
	}
	wantClip := func(why, want string) {
		t.Helper()
		wantClipAged(why, want, 0, 2000)
	}
	last := func() clipKey { return s.clipMarkNow().last }

	big := strings.Repeat("x", 300<<10)
	copied(win.ClipText, big)
	if m := p.nextMsg(t, 5*time.Second); m.T != "pcclip" || m.Empty {
		t.Fatalf("too big: %q (emptied %v) came, want pcclip", m.T, m.Empty)
	}
	if m := p.nextMsg(t, 5*time.Second); m.T != "toast" || !strings.Contains(m.S, "300 KB") || !m.Clip {
		t.Fatalf("too big: %q %q (the clipboard's %v) came, want a toast of the clipboard's that says 300 KB", m.T, m.S, m.Clip)
	}
	wantNothing("too big, after the toast")
	copied(win.ClipText, big)
	wantNothing("too big, copied again")

	// A text whose message is limit bytes exactly with the widest age, with
	// what JSON would make six bytes of; and one a byte longer.
	empty := len(clipMessage("", clipAgeWidest))
	fits := strings.Repeat("<a&b>", (limit-empty)/5)
	fits += strings.Repeat("y", limit-empty-len(fits))
	if n := len(clipMessage(fits, clipAgeWidest)); n != limit {
		t.Fatalf("the message is %d bytes, want %d", n, limit)
	}
	copied(win.ClipText, fits+"y")
	if m := p.nextMsg(t, 5*time.Second); m.T != "pcclip" {
		t.Fatalf("a byte too big: %q came, want pcclip", m.T)
	}
	if m := p.nextMsg(t, 5*time.Second); m.T != "toast" || !m.Clip {
		t.Fatalf("a byte too big: %q (the clipboard's %v) came, want a toast of the clipboard's", m.T, m.Clip)
	}
	copied(win.ClipText, fits)
	wantClip("fits", fits)
	copied(win.ClipText, fits)
	wantNothing("fits, copied again")

	// How long ago the text was copied (while the app was away, say), as of
	// when the message goes: a "clip" that waited behind another bulk
	// message counts the wait.
	copiedAgo(win.ClipText, "away", 3*time.Second)
	wantClipAged("copied 3 s ago", "away", 3000, 5000)
	at := time.Now()
	s.bulkMu.Lock() // another bulk message goes meanwhile
	go s.pcCopied(pcCopy{kind: win.ClipText, text: "behind", at: at}, s.clipMarkNow())
	time.Sleep(400 * time.Millisecond)
	s.bulkMu.Unlock()
	wantClipAged("waited 0.4 s to go", "behind", 400, 2400)

	// A picture, a clipboard emptied, a private copy: the phone hears of
	// them (and how long ago: say while the app was away), and the same
	// text copied after one goes again.
	copiedAgo(win.ClipNoText, "", 3*time.Second)
	if m := p.nextMsg(t, 5*time.Second); m.T != "pcclip" || m.Empty || m.Age < 3000 || m.Age > 5000 {
		t.Fatalf("a picture copied 3 s ago: %+v came, want pcclip, not emptied, 3000 ms old", m)
	}
	copied(win.ClipText, "short")
	wantClip("after a picture", "short")
	copied(win.ClipEmpty, "")
	if m := p.nextMsg(t, 5*time.Second); m.T != "pcclip" || !m.Empty {
		t.Fatalf("emptied: %+v came, want pcclip, emptied", m)
	}
	copied(win.ClipPrivate, "")
	if m := p.nextMsg(t, 5*time.Second); m.T != "pcclip" || m.Empty || m.Age > 2000 {
		t.Fatalf("a private copy: %+v came, want pcclip, not emptied, just made", m)
	}
	copied(win.ClipText, "short")
	wantClip("after a private copy", "short")
	copied(win.ClipSame, "")
	wantNothing("nothing new")

	// Text the phone gave the PC (phoneCopied but for the clipboard:
	// clipTook), copied on the PC, does not go back. Files from the phone
	// leave no text on the clipboard that the phone knows of: text it had
	// from the PC goes again when copied there.
	s.clipTook(keyOf("the phone's"))
	copied(win.ClipText, "the phone's")
	wantNothing("the phone's own text")
	copied(win.ClipText, "short")
	wantClip("before files", "short")
	s.clipTook(clipKey{})
	copied(win.ClipText, "short")
	wantClip("after files", "short")

	// Copies found on the PC before the phone's copy went on the clipboard
	// there: the phone hears nothing of them (it has the newer copy), also
	// of one that waited to go behind another bulk message.
	was := s.clipMarkNow()
	s.clipTook(keyOf("the phone's"))
	s.pcCopied(pcCopy{kind: win.ClipNoText, at: time.Now()}, was)
	wantNothing("a picture found before the phone's copy came")
	s.bulkMu.Lock() // the PC's copy waits to go
	was = s.clipMarkNow()
	went := make(chan struct{})
	go func() { s.pcCopied(pcCopy{kind: win.ClipText, text: "the PC's", at: time.Now()}, was); close(went) }()
	s.clipTook(keyOf("the phone's newer"))
	s.bulkMu.Unlock()
	<-went
	wantNothing("the PC's copy, which waited while the phone's came")
	if last() != keyOf("the phone's newer") {
		t.Fatal("clipLast moved for a copy the phone did not hear of")
	}
	if err := s.sendBulkRaw("icon", func() []byte { return nil }); !errors.Is(err, errOvertaken) {
		t.Fatalf("a bulk message out of date: %v", err)
	}
	wantNothing("a bulk message out of date")
	copied(win.ClipText, "the PC's")
	wantClip("found after the phone's copy", "the PC's")

	// The phone heard of a copy on the PC, but the phone's own went on the
	// clipboard there meanwhile: which of the two the phone has is not
	// known, and the next copy on the PC goes, whatever it is.
	was = s.clipMarkNow()
	s.clipTook(keyOf("the phone's"))
	s.clipHeard(keyOf("the PC's"), was.gen)
	if last() != (clipKey{}) {
		t.Fatal("clipLast is the text of one of the two copies")
	}
	copied(win.ClipText, "the phone's")
	wantClip("copied after the two", "the phone's")

	// A message the phone does not take at all is not sent, and said so.
	if err := s.sendCtrl(map[string]any{"t": "apps", "pad": strings.Repeat("z", 262144)}); err == nil {
		t.Fatal("a message bigger than the phone takes was sent")
	}
	s.mu.Lock()
	fails := s.ctrlFails
	s.mu.Unlock()
	if fails != 1 {
		t.Fatalf("%d failures counted, want 1", fails)
	}
	wantNothing("a message too big")
	if err := s.sendCtrl(map[string]any{"t": "pong"}); err != nil {
		t.Fatalf("after a message too big: %v", err)
	}
	if typ, _ := p.next(t, 5*time.Second); typ != "pong" {
		t.Fatalf("after a message too big: %q came", typ)
	}
	close(s.done)
	if err := s.sendBulk(map[string]any{"t": "icon"}); !errors.Is(err, errCtrlClosed) {
		t.Fatalf("a bulk message after the session ended: %v", err)
	}
}

// Bulk messages go as the phone acknowledges them: what waits
// unacknowledged stays under ctrlBulkHigh and one message, so a small
// message sent meanwhile passes most of the bulk; and they go on when it
// falls, as pion says (here nothing else wakes the sender).
func TestSendBulkPaced(t *testing.T) {
	const (
		rate  = 40_000_000 // bits a second: 5 MB/s
		n     = 60
		size  = 20 << 10
		small = "pong"
	)
	p := newPair(t, 262144, rate)
	s := p.session()
	setRecheck(t, time.Hour)

	var sent atomic.Int32
	var sendErr error // the sender's, once it is done
	var sender sync.WaitGroup
	sender.Add(1)
	// The sender stops, should it still wait, before the test ends.
	t.Cleanup(func() { close(s.done); sender.Wait() })
	var most atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // what waits on the channel, looked at often
		defer wg.Done()
		for {
			if a := p.ctrl.BufferedAmount(); a > most.Load() {
				most.Store(a)
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { close(stop); wg.Wait() })
	t0 := time.Now()
	go func() {
		defer sender.Done()
		for i := 0; i < n; i++ {
			pad := strings.Repeat("i", size-40)
			if err := s.sendBulk(map[string]any{"t": "icon", "s": pad}); err != nil {
				sendErr = fmt.Errorf("icon %d: %w", i, err)
				return
			}
			sent.Add(1)
		}
	}()
	for sent.Load() < 5 {
		if time.Since(t0) > 10*time.Second {
			t.Fatalf("%d bulk messages sent in 10 s: the sender is not woken", sent.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if err := s.sendCtrl(map[string]any{"t": small}); err != nil {
		t.Fatal(err)
	}
	before := -1
	for i := 0; i <= n; i++ {
		typ, _ := p.next(t, 10*time.Second)
		switch typ {
		case "icon":
		case small:
			before = i
		default:
			t.Fatalf("message %d: %q, after %d bulk messages sent", i, typ, sent.Load())
		}
	}
	took := time.Since(t0)
	sender.Wait()
	if sendErr != nil {
		t.Error(sendErr)
	}
	// What waits: ctrlBulkHigh, one bulk message, the small one and the
	// messages' own bytes on the way.
	if bound := uint64(ctrlBulkHigh + size + 1024); most.Load() > bound {
		t.Errorf("%d bytes waited on the channel at most, want no more than %d", most.Load(), bound)
	}
	if before < 0 || before > n/2 {
		t.Errorf("the small message came after %d of %d bulk messages", before, n)
	}
	if took > 5*time.Second { // 1.2 MB at 5 MB/s: a quarter of a second
		t.Errorf("the bulk took %v", took)
	}
	t.Logf("%d messages of %d kB in %v, at most %d kB waiting, the small one after %d", n, size>>10, took.Round(time.Millisecond), most.Load()>>10, before)
}
