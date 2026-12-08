//go:build windows

package host

import (
	"io"
	"log"
	"testing"
	"time"

	"palmdesk/internal/capture"
)

// The ceiling under loss: one bad report is not enough, loss that keeps up
// takes it down a step, and a clean line brings it back a step at a time.
func TestLossMovesTheCeiling(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	s := &Session{chosen: 8_000_000, path: pathInternet}
	s.bitrate = s.targetBitrateLocked() // 16 Mbit/s
	report := func(sec, f float64) lossStep {
		step := s.lossJudgeLocked(f, at(sec), true, 200<<10)
		if step != lossStay {
			s.retargetLocked()
		}
		return step
	}

	// One report with 90% loss (a burst), then clean: nothing happens.
	if got := report(20, 0.90); got != lossStay {
		t.Fatalf("one bad report moved the ceiling (%v)", got)
	}
	if got := report(21, 0); got != lossStay || s.bitrate != 16_000_000 {
		t.Fatalf("after a clean report: step %v, ceiling %d", got, s.bitrate)
	}
	// Two heavy reports in a row: down to 60%.
	report(30, 0.12)
	if got := report(31, 0.15); got != lossDown || s.bitrate != 9_600_000 {
		t.Fatalf("two heavy reports: step %v, ceiling %d, want down to 9.6M", got, s.bitrate)
	}
	// More loss right away does not take it down again (lossCalm), and at
	// the lower ceiling the phone loses much less than before: it helped.
	report(32, 0.05)
	if got := report(33, 0.05); got != lossStay {
		t.Fatalf("a second step within lossCalm: %v", got)
	}
	for sec := 34.0; sec < 38; sec++ {
		if got := report(sec, 0.01); got != lossStay {
			t.Fatalf("a clean enough report at the lower ceiling moved it: %v", got)
		}
	}
	// Three light reports in a row, after the calm: down again.
	report(45, 0.03)
	report(46, 0.03)
	if got := report(47, 0.03); got != lossDown || s.bitrate != 5_760_000 {
		t.Fatalf("three light reports: step %v, ceiling %d, want down to 5.76M", got, s.bitrate)
	}
	// Clean for lossBack: up by lossUp, and again, until the cap is gone.
	if got := report(47+29, 0); got != lossStay {
		t.Fatalf("it went up before lossBack: %v", got)
	}
	if got := report(47+31, 0); got != lossRise || s.bitrate != 7_488_000 {
		t.Fatalf("after 31 s clean: step %v, ceiling %d, want 7.488M", got, s.bitrate)
	}
	if got := report(47+62, 0); got != lossRise || s.bitrate != 9_734_400 {
		t.Fatalf("second rise: step %v, ceiling %d", got, s.bitrate)
	}
	report(47+93, 0)
	if got := report(47+124, 0); got != lossRise || s.bitrate != 16_000_000 || s.lossCap != 0 {
		t.Fatalf("last rise: step %v, ceiling %d, cap %d, want 16M and no cap", got, s.bitrate, s.lossCap)
	}
	// Nothing more to rise to.
	if got := report(47+200, 0); got != lossStay {
		t.Fatalf("a rise with no cap: %v", got)
	}
}

// A line that loses as much at the lower ceiling as before does not lose it
// for what is sent: the ceiling goes back, and loss is left alone a while.
func TestLossThatComingDownDoesNotHelp(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	s := &Session{chosen: 8_000_000, path: pathInternet, steady: true}
	s.bitrate = s.targetBitrateLocked() // 16 Mbit/s
	report := func(sec, f float64, sent int) lossStep {
		step := s.lossJudgeLocked(f, at(sec), true, sent)
		if step != lossStay {
			s.retargetLocked()
		}
		return step
	}
	// Of a few packets, half lost: says nothing.
	for sec := 1.0; sec < 6; sec++ {
		if got := report(sec, 0.5, 4<<10); got != lossStay {
			t.Fatalf("a report on 4 KB moved the ceiling: %v", got)
		}
	}
	report(10, 0.20, 200<<10)
	if got := report(11, 0.20, 200<<10); got != lossDown || s.bitrate != 9_600_000 {
		t.Fatalf("two heavy reports: step %v, ceiling %d, want down to 9.6M", got, s.bitrate)
	}
	// At 9.6 Mbit/s it loses the same (reports on little traffic between
	// them do not count): the fifth report takes the ceiling back.
	for i := 0; i < 4; i++ {
		report(14+float64(i)*2, 0.9, 2<<10)
		if got := report(15+float64(i)*2, 0.18, 150<<10); got != lossStay {
			t.Fatalf("report %d at the lower ceiling: %v", i, got)
		}
	}
	if got := report(23, 0.19, 150<<10); got != lossVain || s.bitrate != 16_000_000 || s.lossCap != 0 {
		t.Fatalf("the fifth report with as much loss: step %v, ceiling %d, cap %d; want back at 16M", got, s.bitrate, s.lossCap)
	}
	// Loss is left alone now...
	for sec := 40.0; sec < 60; sec++ {
		if got := report(sec, 0.3, 200<<10); got != lossStay {
			t.Fatalf("loss moved the ceiling %v s after it was found not to help: %v", sec-23, got)
		}
	}
	// ...until lossDeafFor is over.
	if got := report(23+lossDeafFor.Seconds()+1, 0.3, 200<<10); got != lossDown {
		t.Fatalf("after lossDeafFor loss counts again: %v", got)
	}
	// Where every picture is kept to its share the floor is higher.
	s2 := &Session{chosen: 8_000_000, path: pathInternet, steady: true, lossCap: 1_000_000}
	if got := s2.targetBitrateLocked(); got != lossFloorSteady {
		t.Errorf("steady, a cap of 1 Mbit/s: ceiling %d, want the floor %d", got, lossFloorSteady)
	}
}

// Loss right after a rise makes the next rise wait twice as long.
func TestLossAfterARiseWaitsLonger(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	s := &Session{chosen: 8_000_000, path: pathInternet}
	s.bitrate = s.targetBitrateLocked()
	report := func(sec, f float64) lossStep {
		step := s.lossJudgeLocked(f, at(sec), true, 200<<10)
		if step != lossStay {
			s.retargetLocked()
		}
		return step
	}
	report(10, 0.2)
	report(11, 0.2) // down to 9.6M
	if got := report(42, 0); got != lossRise {
		t.Fatalf("no rise after 31 s clean: %v", got)
	}
	report(53, 0.2)
	if got := report(54, 0.2); got != lossDown {
		t.Fatalf("no step down when the loss came back: %v", got)
	}
	if s.lossWait != 2*lossBack {
		t.Fatalf("the wait is %v, want %v", s.lossWait, 2*lossBack)
	}
	if got := report(54+45, 0); got != lossStay {
		t.Fatalf("it rose after 45 s though the wait doubled: %v", got)
	}
	if got := report(54+61, 0); got != lossRise {
		t.Fatalf("no rise after the doubled wait: %v", got)
	}
}

// Reports do not count while the picture is not being sent, nor right after
// a burst went out.
func TestLossIgnoredWhileSettling(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	s := &Session{chosen: 8_000_000, path: pathLAN}
	s.bitrate = s.targetBitrateLocked()
	s.lossQuiet = t0.Add(lossSettle)
	for i := 0; i < 5; i++ {
		if got := s.lossJudgeLocked(0.5, t0.Add(time.Duration(i)*400*time.Millisecond), true, 200<<10); got != lossStay {
			t.Fatalf("report %d inside the settling time moved the ceiling", i)
		}
	}
	for i := 0; i < 5; i++ {
		if got := s.lossJudgeLocked(0.5, t0.Add(time.Minute+time.Duration(i)*time.Second), false, 200<<10); got != lossStay {
			t.Fatalf("report %d while not live moved the ceiling", i)
		}
	}
	s.lossJudgeLocked(0.5, t0.Add(2*time.Minute), true, 200<<10)
	if got := s.lossJudgeLocked(0.5, t0.Add(2*time.Minute+time.Second), true, 200<<10); got != lossDown || s.lossCap != 24_000_000 {
		t.Fatalf("two heavy reports when live: %v, cap %d", got, s.lossCap)
	}
}

func TestSameNetwork(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"192.168.1.10", "192.168.1.20", true},             // home Wi-Fi
		{"2001:db8:a:1::10", "2001:db8:b:2::5678", false},  // home ↔ mobile data
		{"2001:db8:a:1::10", "2001:db8:a:1:1234::1", true}, // one home /64
		{"10.0.0.2", "192.168.1.2", false},
		{"192.168.1.10", "2001:db8::1", false},
		{"fe80::1", "fe80::2", true},
		{"100.64.1.2", "100.64.1.3", false}, // carrier NAT, not a home network
		{"8.8.8.8", "8.8.4.4", false},
		{"bad", "192.168.1.1", false},
	} {
		if got := sameNetwork(c.a, c.b); got != c.want {
			t.Errorf("sameNetwork(%s, %s) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestTargetBitrate(t *testing.T) {
	for _, c := range []struct {
		chosen  int
		path    pathKind
		lossCap int
		want    int
	}{
		{8_000_000, pathUnknown, 0, 8_000_000},
		{8_000_000, pathLAN, 0, 40_000_000},
		{2_000_000, pathLAN, 0, 40_000_000},
		{8_000_000, pathInternet, 0, 16_000_000},
		{12_000_000, pathInternet, 0, 24_000_000},
		{8_000_000, pathRelay, 0, 3_000_000},
		{2_000_000, pathRelay, 0, 2_000_000},
		{8_000_000, pathInternet, 9_600_000, 9_600_000},
		{8_000_000, pathLAN, 24_000_000, 24_000_000},
		{8_000_000, pathInternet, 1_000_000, 2_000_000}, // never below the floor
		{1_000_000, pathInternet, 1_000_000, 1_000_000}, // unless the phone picked less
	} {
		s := &Session{chosen: c.chosen, path: c.path, lossCap: c.lossCap}
		if got := s.targetBitrateLocked(); got != c.want {
			t.Errorf("chosen %d on %v, cap %d: %d, want %d", c.chosen, c.path, c.lossCap, got, c.want)
		}
	}
	// Before the path is known: a phone that asked over the local network
	// starts at the ceiling there, one that asked through the server at its
	// pick; once the path is known, it decides.
	lan := &Session{chosen: 8_000_000, via: "lan"}
	if got := lan.targetBitrateLocked(); got != lanBitrate {
		t.Errorf("asked over the local network, path unknown: %d, want %d", got, lanBitrate)
	}
	if got := (&Session{chosen: 8_000_000, via: "server"}).targetBitrateLocked(); got != 8_000_000 {
		t.Errorf("asked through the server, path unknown: %d, want 8M", got)
	}
	lan.path = pathRelay
	if got := lan.targetBitrateLocked(); got != relayBitrate {
		t.Errorf("asked over the local network, relayed: %d, want %d", got, relayBitrate)
	}
}

// Over the relay the phone's reports show no loss however little gets
// through: sending that keeps falling behind its pace takes the ceiling
// down instead, and while it does the ceiling does not go back up.
func TestBehindTakesTheRelayCeilingDown(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	s := &Session{chosen: 8_000_000, path: pathRelay}
	s.bitrate = s.targetBitrateLocked() // 3 Mbit/s
	// behind: a report at sec that finds sending behind since from.
	behind := func(sec, from float64) bool {
		down := s.behindJudgeLocked(at(from), at(sec), true)
		if down {
			s.retargetLocked()
		}
		return down
	}
	if behind(10, 10) || behind(10.5, 10) {
		t.Fatalf("sending behind for less than %v took the ceiling down", behindFor)
	}
	if !behind(11, 10) || s.bitrate != 2_000_000 {
		t.Fatalf("behind for %v: ceiling %d, want down to the floor, 2M", behindFor, s.bitrate)
	}
	if behind(30, 10) {
		t.Fatal("a step below the floor")
	}
	// Behind at 30 s: no rise 12 s later...
	if got := s.lossJudgeLocked(0, at(42), true, 200<<10); got != lossStay {
		t.Fatalf("it rose while sending was behind: %v", got)
	}
	// ...but after lossBack on time, a step up.
	if got := s.lossJudgeLocked(0, at(61), true, 200<<10); got != lossRise {
		t.Fatalf("no rise after %v on time: %v", lossBack, got)
	}
	s.retargetLocked()
	if s.bitrate != 2_600_000 {
		t.Fatalf("after the rise: %d, want 2.6M", s.bitrate)
	}
	// Behind again soon after the rise (not within lossCalm of it, as with
	// loss): down, and the next rise waits twice as long.
	if behind(63, 62) {
		t.Fatal("a step down within lossCalm of the rise")
	}
	if !behind(72, 62) || s.bitrate != 2_000_000 || s.lossWait != 2*lossBack {
		t.Fatalf("behind soon after the rise: ceiling %d, wait %v", s.bitrate, s.lossWait)
	}

	// Elsewhere loss says it, not this; nor while the picture is not sent.
	other := &Session{chosen: 8_000_000, path: pathInternet}
	other.bitrate = other.targetBitrateLocked()
	if other.behindJudgeLocked(at(95), at(100), true) {
		t.Error("sending behind took the ceiling down straight over the internet")
	}
	relay := &Session{chosen: 8_000_000, path: pathRelay}
	relay.bitrate = relay.targetBitrateLocked()
	if relay.behindJudgeLocked(at(95), at(100), false) {
		t.Error("sending behind took the ceiling down while the picture was not sent")
	}
	if relay.behindJudgeLocked(time.Time{}, at(100), true) || !relay.lossSeen.IsZero() {
		t.Error("a report on time counted")
	}

	// Right after a burst (the picture going out with what was kept, a new
	// encoder's keyframe) what it left waiting says nothing about the line,
	// and behindFor counts from the end of that time.
	burst := &Session{chosen: 8_000_000, path: pathRelay}
	burst.bitrate = burst.targetBitrateLocked()
	burst.lossQuiet = at(200).Add(lossSettle) // a burst at 200 s
	if burst.behindJudgeLocked(at(200.2), at(202), true) || !burst.lossSeen.IsZero() {
		t.Fatal("sending behind right after a burst counted")
	}
	end := 200 + lossSettle.Seconds()
	if burst.behindJudgeLocked(at(200.2), at(end+0.5), true) {
		t.Fatalf("behind since the burst, %v after it settled: the ceiling came down", 500*time.Millisecond)
	}
	if !burst.behindJudgeLocked(at(200.2), at(end+behindFor.Seconds()), true) || burst.lossCap != 2_000_000 {
		t.Fatalf("behind for %v after the burst settled: cap %d, want down to 2M", behindFor, burst.lossCap)
	}
}

// Over the relay the ceiling comes down while the line still takes what was
// left after frames were cut (the frames cut count as sending behind, so it
// often does). The encoder for the lower ceiling starts once the line has
// taken it, though one started with the old ceiling is on its way: started
// at once, its keyframe would only wait behind what was left.
func TestStepDownWhileTheLineDrains(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	s := &Session{st: st, log: log.New(io.Discard, "", 0), chosen: 8_000_000, path: pathRelay, videoReady: true, connected: true}
	s.bitrate = s.targetBitrateLocked() // 3 Mbit/s
	var rates []int                     // the ceiling each encoder started with, read as newEncoder reads it
	st.start = func(kind encKind) (*capture.Encoder, error) {
		s.mu.Lock()
		rates = append(rates, s.bitrate)
		s.mu.Unlock()
		return l.start(kind)
	}
	drained := cutStream(t, st, slot(1, kindNormal))
	c := slot(2, kindNormal) // started a moment before, with the old ceiling: its keyframe is on its way
	c.at, c.seen = time.Now(), false
	st.mu.Lock()
	st.cand = c
	st.behindSince = time.Now().Add(-2 * time.Second) // the reports have found sending behind for 2 s
	st.mu.Unlock()

	s.noteLoss(0)
	s.mu.Lock()
	br := s.bitrate
	s.mu.Unlock()
	if br != lossFloor {
		t.Fatalf("sending behind for 2 s over the relay: ceiling %d, want down to %d", br, lossFloor)
	}
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		if _, _, due := waitState(st); due {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the encoder for the lower ceiling was not put off till the line took what was left")
		}
	}
	select {
	case <-l.tried:
		t.Fatal("an encoder started while the line still took what was left")
	case <-time.After(50 * time.Millisecond):
	}
	drained() // the line took it
	select {
	case k := <-l.tried:
		if k != kindNormal {
			t.Fatalf("a %v encoder for the phone that watches", k)
		}
	case <-time.After(time.Second):
		t.Fatal("no encoder started once the line took what was left")
	}
	s.mu.Lock()
	got := append([]int(nil), rates...)
	s.mu.Unlock()
	if len(got) != 1 || got[0] != lossFloor {
		t.Fatalf("encoders started with %v, want one with the lower ceiling, %d", got, lossFloor)
	}
}

// A line straight over the internet that loses packets gets every packet
// twice for a while, then once again to see; when it still loses, twice for
// longer.
func TestSendingTwice(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	s := &Session{chosen: 8_000_000, path: pathInternet, steady: true}
	const much, little = 200 << 10, 4 << 10
	if got := s.twiceJudgeLocked(0.5, at(1), true, little); got != 0 {
		t.Fatalf("a report on 4 KB turned it on: %d", got)
	}
	if got := s.twiceJudgeLocked(0.02, at(2), true, much); got != 0 {
		t.Fatalf("2%% turned it on: %d", got)
	}
	if got := s.twiceJudgeLocked(0.05, at(3), true, much); got != 1 || !s.twice {
		t.Fatalf("5%% lost: %d, twice %v; want it on", got, s.twice)
	}
	// With the copies the phone reports almost nothing lost: it stays on
	// for twiceFor, then goes off.
	if got := s.twiceJudgeLocked(0.002, at(200), true, much); got != 0 {
		t.Fatalf("it changed %v after going on: %d", 197*time.Second, got)
	}
	off := 3 + twiceFor.Seconds() + 1
	if got := s.twiceJudgeLocked(0, at(off), true, much); got != -1 || s.twice {
		t.Fatalf("after twiceFor: %d, twice %v; want it off", got, s.twice)
	}
	// The line still loses: on again, for twice as long.
	if got := s.twiceJudgeLocked(0.06, at(off+5), true, much); got != 1 || s.twiceHold != 2*twiceFor {
		t.Fatalf("loss right after it went off: %d, kept up for %v; want on for %v", got, s.twiceHold, 2*twiceFor)
	}
	// Not on the local network, not while it is forced for a test.
	lan := &Session{chosen: 8_000_000, path: pathLAN}
	if got := lan.twiceJudgeLocked(0.3, at(1), true, much); got != 0 {
		t.Errorf("the local network: %d", got)
	}
	forced := &Session{chosen: 8_000_000, path: pathInternet, twiceForced: -1}
	if got := forced.twiceJudgeLocked(0.3, at(1), true, much); got != 0 {
		t.Errorf("forced off for a test: %d", got)
	}
}
