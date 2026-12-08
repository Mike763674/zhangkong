//go:build windows

package host

import (
	"bytes"
	"net"
	"sync"
	"time"
)

// The video is constant-quality VBR (see capture.Options): a still screen
// costs almost nothing and the bitrate is only a ceiling, reached when the
// whole picture moves, as when a page scrolls. Too low a ceiling blurs a
// moving page: on a 6.7-megapixel phone screen at 60 fps, a fast scroll of
// text measured (luma SSIM, median) 0.906 at 8 Mbit/s with preset p1,
// 0.971 at 16 with p4 and 0.994 at 40 with p4 (it then averaged 20).
// So the ceiling follows the path the picture takes:
//
//   - the local network: lanBitrate, whatever quality the phone picked;
//   - straight over the internet (the phone on mobile data): twice the
//     phone's pick ("标准" 8 → 16), lowered while the phone reports loss;
//   - the TURN relay (TCP to the VPS): relayBitrate at most.
//
// Loss that keeps up means the line cannot carry the ceiling: it comes down
// a step, and goes back up a step at a time once the line has been clean
// for a while. (It used to come down on one bad report and stay down for
// the session: a third of the sessions on 2026-12-05 lost bitrate that way,
// several within seconds of connecting, when everything kept for the phone
// went out in one burst. That burst is paced now, see pacer.go.)
const (
	lanBitrate   = 40_000_000
	maxBitrate   = 40_000_000
	relayBitrate = 3_000_000
	lossFloor    = 2_000_000

	lossSome         = 0.02             // a report with this much loss counts...
	lossReports      = 3                // ...when this many come in a row (about 3 s),
	lossMuch         = 0.10             // or with this much...
	lossHeavyReports = 2                // ...two in a row
	lossCalm         = 10 * time.Second // between two steps down
	lossShare        = 0.6              // a step down keeps this much of the ceiling

	// lossSettle: reports this soon after the picture starts, comes back or
	// changes encoders do not count: a key frame just went out, and what it
	// lost says little about the line.
	lossSettle = 2500 * time.Millisecond
	// lossBack: this long without loss and the ceiling goes back up by
	// lossUp. When the loss returns right after, the next wait doubles (up
	// to lossBackMax): a line that cannot carry more is not asked again and
	// again.
	lossBack    = 30 * time.Second
	lossBackMax = 5 * time.Minute
	lossUp      = 1.3

	// A report counts only when lossWeigh bytes went out in its second: of
	// a few packets, one lost is a large share and says nothing.
	lossWeigh = 30 << 10
	// Whether coming down helped is asked after lossTries reports at the
	// lower ceiling: when the phone still loses lossHelped of what it lost
	// before, the amount sent is not what loses the packets (a mobile line
	// in the evening: the user's lost 9-58% at 24, 14, 5 and 3 Mbit/s alike,
	// 2026-12-06, and the ceiling went down to 3 Mbit/s for nothing: 6 KB a
	// picture). The ceiling goes back to where it was, and loss is left
	// alone for lossDeafFor.
	lossTries   = 5
	lossHelped  = 0.6
	lossDeafFor = 10 * time.Minute
	// lossFloorSteady is the floor where every picture is kept to its share
	// (steadyFor): 12 KB a picture, about the least a screen of text takes.
	lossFloorSteady = 6_000_000

	// A line straight over the internet that loses twiceFrom of a second's
	// packets gets every packet twice (pacer.setTwice) for twiceFor after
	// the last such report. With the copies the phone's reports show only
	// what was lost both times, so whether the line still loses is found
	// out by sending once again when the time is up; when it does, the next
	// time is twice as long (twiceMost at most). The user's mobile line lost
	// 4-9% with pictures kept to their share (2026-12-06), which left most
	// pictures of a terminal flying past waiting for a packet to be sent
	// again, 150-340 ms on the phone.
	twiceFrom = 0.03
	twiceFor  = 5 * time.Minute
	twiceMost = 30 * time.Minute

	// Over the relay nothing is lost (TCP): a line to it that does not carry
	// the ceiling shows as sending falling behind its pace (pacer.late), not
	// in the phone's reports. Reports that find it more than behindSome
	// behind (or find frames cut for it, see stream.shedLocked) for
	// behindFor without a break (about two reports in a row) take the
	// ceiling down as loss does elsewhere. Pacing alone never puts sending
	// behind; a burst does on a slow relay (the picture going out with what
	// was kept, coming back, a new encoder's keyframe): as with loss,
	// reports within lossSettle of one do not count, and behindFor counts
	// from the end of that time. A report less than behindLookGap after the
	// last one looked at (another block of the same report) says nothing
	// new.
	behindSome    = 300 * time.Millisecond
	behindFor     = time.Second
	behindLookGap = 200 * time.Millisecond
)

// steadyFor reports whether the encoder keeps every picture to its share of
// the ceiling (capture.Options.Steady) on a path; via is how the phone
// asked to connect ("lan" or "server"), for before the path is known.
//
// Straight over the internet it does. With pictures as big as their quality
// needs, as on the local network, a terminal flying past sent 400-860 KB
// within a quarter of a second, a new screenful every 16 ms: the user's
// phone on mobile data (2026-12-06) reported 19% and 58% of packets lost in
// those seconds and showed the pictures in clumps, with waits of 200-340 ms
// between them for what had to be sent again; a connection's first picture
// needed 654 KB and 203 requests to send again. The relay keeps the other
// way: it goes over TCP, which loses nothing, and its ceiling is low.
func steadyFor(path pathKind, via string) bool {
	return path == pathInternet || (path == pathUnknown && via != "lan")
}

// What a phone's sessions learned about the line straight over the internet:
// the ceiling loss brought it down to. The next session starts there
// instead of at the top. (Sessions are short, a look of ten seconds to a
// minute: each began at 16 or 24 Mbit/s, lost a fifth to a half of its
// packets in its first busy moment and came down, and the next began at
// the top again.)
var lineMemo = struct {
	sync.Mutex
	m map[string]lineNote
}{m: map[string]lineNote{}}

type lineNote struct {
	ceiling int
	deaf    time.Time // loss is left alone until then (see lossDeafFor)
	twice   time.Time // every packet goes out twice until then (see twiceFor)
	at      time.Time
}

const lineMemoFor = 30 * time.Minute

// rememberLine notes the ceiling loss left a phone's line at (0: none),
// until when loss is not to move it, and until when every packet goes out
// twice.
func rememberLine(phone string, ceiling int, deaf, twice time.Time) {
	lineMemo.Lock()
	defer lineMemo.Unlock()
	now := time.Now()
	if ceiling <= 0 && !deaf.After(now) && !twice.After(now) {
		delete(lineMemo.m, phone)
		return
	}
	lineMemo.m[phone] = lineNote{ceiling, deaf, twice, now}
}

// recallLine is what the phone's last sessions learned about its line, if
// that is recent: the ceiling they were brought down to (0: none), until
// when loss is left alone, and until when every packet goes out twice.
func recallLine(phone string) (n lineNote, ok bool) {
	lineMemo.Lock()
	defer lineMemo.Unlock()
	n, ok = lineMemo.m[phone]
	if !ok || time.Since(n.at) > lineMemoFor {
		return lineNote{}, false
	}
	return n, true
}

type pathKind int

const (
	pathUnknown pathKind = iota
	pathLAN
	pathInternet
	pathRelay
)

func (k pathKind) String() string {
	switch k {
	case pathLAN:
		return "local network"
	case pathInternet:
		return "internet"
	case pathRelay:
		return "relay"
	}
	return "unknown path"
}

// sameNetwork reports whether two candidate addresses are on one local
// network: private IPv4 addresses in the same /16, IPv6 addresses in the
// same /64 (a home network's prefix), or link-local ones.
func sameNetwork(a, b string) bool {
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia == nil || ib == nil {
		return false
	}
	if ia.IsLinkLocalUnicast() && ib.IsLinkLocalUnicast() {
		return true
	}
	a4, b4 := ia.To4(), ib.To4()
	if a4 != nil || b4 != nil {
		return a4 != nil && b4 != nil && a4.IsPrivate() && b4.IsPrivate() && a4[0] == b4[0] && a4[1] == b4[1]
	}
	return bytes.Equal(ia.To16()[:8], ib.To16()[:8])
}

// targetBitrateLocked is the ceiling for the phone's pick on the current
// path. Before the path is known, a phone that asked over the local network
// gets the local network's (as with steadyFor): the encoder then starts as
// it stays, instead of starting again when the path is known.
func (s *Session) targetBitrateLocked() int {
	br := s.chosen
	switch s.path {
	case pathUnknown:
		if s.via == "lan" {
			br = lanBitrate
		}
	case pathLAN:
		br = lanBitrate
	case pathInternet:
		br = min(2*br, maxBitrate)
	case pathRelay:
		br = min(br, relayBitrate)
	}
	if s.lossCap > 0 {
		br = min(br, s.lossCap)
	}
	return max(br, min(s.lossFloorLocked(), s.chosen))
}

// lossFloorLocked is the lowest ceiling loss can bring.
func (s *Session) lossFloorLocked() int {
	if s.steady {
		return lossFloorSteady
	}
	return lossFloor
}

// retargetLocked moves the bitrate to the target; it reports whether the
// encoder must start again for it.
func (s *Session) retargetLocked() bool {
	br := s.targetBitrateLocked()
	if br == s.bitrate {
		return false
	}
	s.bitrate = br
	return s.videoReady
}

// lossStep is what a receiver report does to the ceiling.
type lossStep int

const (
	lossStay lossStep = iota
	lossDown
	lossRise
	lossVain   // coming down did not help: back up, and loss is left alone for a while
	lossBehind // down: sending to the relay keeps falling behind (see behindSome)
)

// lossJudgeLocked takes one receiver report (the fraction of packets the
// phone lost since the last one, about a second ago) and says whether the
// ceiling moves. live: the phone is being sent the picture now; sent: the
// bytes that went out since the last report.
func (s *Session) lossJudgeLocked(f float64, now time.Time, live bool, sent int) lossStep {
	if !live || now.Before(s.lossQuiet) {
		s.lossRun, s.lossHeavy, s.lossSum = 0, 0, 0
		return lossStay
	}
	weighs := sent >= lossWeigh
	if !weighs && f >= lossSome {
		return lossStay // a packet or two of a few
	}
	if f >= lossSome {
		s.lossRun++
		s.lossSum += f
		s.lossSeen = now
	} else if weighs {
		s.lossRun, s.lossSum = 0, 0
	}
	if f >= lossMuch {
		s.lossHeavy++
	} else if weighs {
		s.lossHeavy = 0
	}
	floor := s.lossFloorLocked()
	if s.lossFrom > 0 && weighs {
		// Did coming down help?
		s.lossTried++
		s.lossTriedSum += f
		if s.lossTried >= lossTries {
			avg, from := s.lossTriedSum/float64(s.lossTried), s.lossFrom
			s.lossFrom, s.lossTried, s.lossTriedSum = 0, 0, 0
			if avg >= lossSome && avg >= lossHelped*s.lossWas {
				s.lossNow = avg
				s.lossCap = 0
				if from < s.targetBitrateLocked() {
					s.lossCap = from
				}
				s.lossDeaf = now.Add(lossDeafFor)
				s.lossRun, s.lossHeavy, s.lossSum, s.lossAt = 0, 0, 0, now
				return lossVain
			}
		}
	}
	wait := s.lossWait
	if wait == 0 {
		wait = lossBack
	}
	switch {
	case (s.lossRun >= lossReports || s.lossHeavy >= lossHeavyReports) && now.Sub(s.lossAt) >= lossCalm && s.bitrate > floor && !now.Before(s.lossDeaf) && s.lossFrom == 0:
		// (Not while it is still being asked whether the last step helped.)
		if !s.lossRaised.IsZero() && now.Sub(s.lossRaised) < lossBack {
			s.lossWait = min(2*wait, lossBackMax) // it had just gone up: the line does not carry that
		}
		s.lossWas, s.lossFrom, s.lossTried, s.lossTriedSum = s.lossSum/float64(max(s.lossRun, 1)), s.bitrate, 0, 0
		s.lossCap = max(floor, int(float64(s.bitrate)*lossShare))
		s.lossRun, s.lossHeavy, s.lossSum, s.lossAt = 0, 0, 0, now
		return lossDown
	case s.lossCap > 0 && f < lossSome && now.Sub(s.lossSeen) >= wait && now.Sub(s.lossAt) >= wait:
		held := s.lossCap
		s.lossCap = 0
		full := s.targetBitrateLocked() // what the path allows by itself
		if up := int(float64(held) * lossUp); up < full {
			s.lossCap = up
		}
		s.lossAt, s.lossRaised = now, now
		s.lossFrom = 0
		return lossRise
	}
	return lossStay
}

// behindJudgeLocked takes, at a receiver report over the relay, since when
// the reports have found sending behind its pace without a break (see
// stream.behind; zero: this one did not), which is what loss is elsewhere
// (see behindSome). It reports whether the ceiling comes down for it, as
// lossJudgeLocked does for loss (a step at most every lossCalm, not below
// the floor, not right after a burst, and not back up while sending stays
// behind).
func (s *Session) behindJudgeLocked(since, now time.Time, live bool) bool {
	if !live || s.path != pathRelay || since.IsZero() || now.Before(s.lossQuiet) {
		// (Right after a burst, what it left waiting says nothing about the
		// line: see lossSettle.)
		return false
	}
	if since.Before(s.lossQuiet) {
		since = s.lossQuiet // behind since the burst: from its end
	}
	s.lossSeen = now
	floor := s.lossFloorLocked()
	if now.Sub(since) < behindFor || now.Sub(s.lossAt) < lossCalm || s.bitrate <= floor || s.lossFrom != 0 {
		return false
	}
	wait := s.lossWait
	if wait == 0 {
		wait = lossBack
	}
	if !s.lossRaised.IsZero() && now.Sub(s.lossRaised) < lossBack {
		s.lossWait = min(2*wait, lossBackMax) // it had just gone up: the line does not carry that
	}
	s.lossCap = max(floor, int(float64(s.bitrate)*lossShare))
	s.lossAt = now
	return true
}

// noteLoss hears the fraction of packets the phone lost (its receiver
// reports, about one a second) and moves the ceiling with it; over the
// relay, also with how far behind sending is.
func (s *Session) noteLoss(f float64) {
	now := time.Now()
	_, bytes, _ := s.st.stats()
	late, since := s.st.behind(now)
	s.mu.Lock()
	if f > 0 {
		s.trialLoss = true
	}
	sent := int(bytes - s.lossBytes)
	s.lossBytes = bytes
	from := s.bitrate
	live := s.connected && !s.paused && s.videoReady
	step := lossBehind
	if !s.behindJudgeLocked(since, now, live) {
		step = s.lossJudgeLocked(f, now, live, sent)
	}
	twice := s.twiceJudgeLocked(f, now, live, sent)
	// What the line does, for the log: at most a line every five seconds.
	say := live && f >= lossSome && sent >= lossWeigh && now.Sub(s.lossSaid) >= 5*time.Second && step == lossStay
	if say {
		s.lossSaid = now
	}
	if twice != 0 {
		rememberLine(s.phoneID, s.lossCap, s.lossDeaf, s.twiceUntil)
		defer s.applyTwice(twice > 0, f)
	}
	if step == lossStay {
		s.mu.Unlock()
		if say {
			s.log.Printf("video: the phone lost %.0f%% of the last second's packets (%d KB sent, ceiling %.0f Mbit/s)", f*100, sent>>10, float64(from)/1e6)
		}
		return
	}
	restart := s.retargetLocked()
	to := s.bitrate
	if restart {
		s.lossQuiet = now.Add(lossSettle) // the new encoder starts with a key frame
	}
	was, still := s.lossWas, s.lossNow
	if s.path == pathInternet {
		rememberLine(s.phoneID, s.lossCap, s.lossDeaf, s.twiceUntil)
	}
	s.mu.Unlock()
	s.st.setBitrate(to)
	switch step {
	case lossDown:
		s.log.Printf("video: the phone lost %.0f%% of packets, ceiling %.0f → %.0f Mbit/s", f*100, float64(from)/1e6, float64(to)/1e6)
	case lossVain:
		s.log.Printf("video: at %.0f Mbit/s the phone still loses %.0f%% (%.0f%% before): the amount sent is not what loses them; back to %.0f Mbit/s, and loss is left alone for %v", float64(from)/1e6, still*100, was*100, float64(to)/1e6, lossDeafFor)
	case lossBehind:
		s.log.Printf("video: sending to the relay keeps falling behind (%d ms now): the line to it does not carry the picture, ceiling %.0f → %.0f Mbit/s", late.Milliseconds(), float64(from)/1e6, float64(to)/1e6)
	default:
		s.log.Printf("video: no loss for a while, ceiling %.0f → %.0f Mbit/s", float64(from)/1e6, float64(to)/1e6)
	}
	if restart {
		// (Over the relay this often comes while the line still takes what
		// was left after frames were cut: the frames cut count as sending
		// behind. The encoder for the new ceiling then starts once it has,
		// see stream.restart.)
		go s.st.restart()
	}
}

// twiceJudgeLocked takes a receiver report and says whether sending every
// packet twice starts (+1), stops (-1) or stays as it is (0). See twiceFrom.
func (s *Session) twiceJudgeLocked(f float64, now time.Time, live bool, sent int) int {
	if s.twiceForced != 0 || s.path != pathInternet || !live {
		return 0
	}
	if sent >= lossWeigh && f >= twiceFrom && !now.Before(s.lossQuiet) {
		hold := s.twiceHold
		if hold == 0 {
			hold = twiceFor
		}
		if !s.twice && !s.twiceOff.IsZero() && now.Sub(s.twiceOff) < time.Minute {
			hold = min(2*hold, twiceMost) // it had just been tried without: the line still loses
		}
		s.twiceHold, s.twiceUntil = hold, now.Add(hold)
		if !s.twice {
			s.twice = true
			return 1
		}
		return 0
	}
	if s.twice && now.After(s.twiceUntil) {
		s.twice, s.twiceOff = false, now
		return -1
	}
	return 0
}

// applyTwice turns sending every packet twice on or off and says so.
func (s *Session) applyTwice(on bool, f float64) {
	s.st.setTwice(on)
	if on {
		s.mu.Lock()
		hold := s.twiceHold
		s.mu.Unlock()
		s.log.Printf("video: the phone lost %.0f%% of a second's packets: every packet goes out twice for the next %v", f*100, hold)
	} else {
		s.log.Printf("video: every packet goes out once again (to see whether the line still loses)")
	}
}

// restartEncoder swaps in a fresh encoder (for a key frame or new
// settings). It starts with a key frame, which goes out as one big burst:
// loss reported right after it does not count against the line. (While the
// line still takes what was left after frames were cut, the encoder starts
// only once it has, see stream.restart: its key frame may then go out after
// that quiet time, as the one the stream asks for itself then does.)
func (s *Session) restartEncoder() {
	s.mu.Lock()
	s.lossQuiet = time.Now().Add(lossSettle)
	s.mu.Unlock()
	go s.st.restart()
}
