//go:build windows

package host

import (
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// The PC's sound goes to a phone that asks for it (ConnectOpts.Audio and
// the "audio" message): what plays on the default output device is captured
// as it is mixed (win.Loopback), made into Opus by FFmpeg (capture.Audio)
// and sent on an audio track. Nothing is captured while the app is in the
// background or the phone has the sound off, and nothing is sent while
// nothing plays.
const audioBitrate = 96_000

// How long after the encoder would not start, or ended by itself, it is
// started again: audioRetry, twice that each time it fails again without
// having sent anything, up to audioRetryMax. Its failures are logged until
// the wait has grown to audioRetryMax; then no more of them are, nor its
// starts, until sound goes out again (one that will never work, such as an
// FFmpeg without libopus, would add two lines a minute for as long as the
// phone has the sound on).
const (
	audioRetry    = 5 * time.Second
	audioRetryMax = time.Minute
)

// audioPump is one run of capture and encoding.
type audioPump struct {
	quit chan struct{} // closed (by audioSync, under Session.mu): stop
	done chan struct{} // closed: it has stopped
}

// stopping reports whether the pump has been told to stop.
func (p *audioPump) stopping() bool {
	select {
	case <-p.quit:
		return true
	default:
		return false
	}
}

// sleep waits for d; false: the pump was told to stop first.
func (p *audioPump) sleep(d time.Duration) bool {
	select {
	case <-p.quit:
		return false
	case <-time.After(d):
		return true
	}
}

// audioSync starts or stops the sound according to what the session is
// doing: it runs while the phone is connected, in front and wants sound.
func (s *Session) audioSync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := s.atrack != nil && s.audioOn && s.connected && !s.paused && !s.closed()
	cur := s.apump
	running := cur != nil && !cur.stopping()
	switch {
	case want && !running:
		// The run before may still be ending: the new one waits for it.
		p := &audioPump{quit: make(chan struct{}), done: make(chan struct{})}
		s.apump = p
		go s.runAudio(p, cur, s.atrack)
	case !want && running:
		close(cur.quit)
	}
}

// runAudio captures and sends until the pump is stopped. It begins once the
// run before (prev, nil for none) has ended: two runs at a time would number
// the same track's packets (one stuck writing to a slow relay, say). A
// device that goes away (the default output changed, headphones unplugged)
// is opened again, and an encoder that would not start or ended by itself
// is started again a little later (audioRetry), so that the sound comes
// back without the phone turning it off and on.
func (s *Session) runAudio(p, prev *audioPump, track *webrtc.TrackLocalStaticRTP) {
	defer close(p.done)
	if prev != nil {
		<-prev.done
	}
	logged := false // something is logged: then so is "sound: off", at the end
	logf := func(format string, a ...any) {
		s.log.Printf("sound: "+format, a...)
		logged = true
	}
	defer func() {
		if logged {
			s.log.Printf("sound: off")
		}
	}()
	said := false       // the loopback's failure is logged: not again until the sound is on
	retry := audioRetry // the wait after the encoder's next failure
	quiet := false      // the encoder fails on and on: not logged until sound goes out
	// failed logs why the encoder failed (see audioRetry) and waits until it
	// is to be started again; false: the pump was stopped meanwhile.
	failed := func(why string) bool {
		switch {
		case quiet:
		case retry < audioRetryMax:
			logf("%s; trying again in %v", why, retry)
		default:
			logf("%s; trying again every %v, not logged again", why, retry)
			quiet = true
		}
		wait := retry
		retry = min(2*retry, audioRetryMax)
		return p.sleep(wait)
	}
	for !p.stopping() {
		lb, err := win.OpenLoopback()
		if err != nil {
			if !said {
				logf("%v", err)
				said = true
			}
			if !p.sleep(3 * time.Second) {
				return
			}
			continue
		}
		enc, err := capture.StartAudio(s.a.St.Cfg.FFmpeg, lb.Format, lb.Rate, lb.Channels, audioBitrate)
		if err != nil {
			lb.Close()
			if !failed(err.Error()) {
				return
			}
			continue
		}
		on := func() { s.log.Printf("sound: on (%d Hz, %d channels, %s)", lb.Rate, lb.Channels, lb.Format) }
		var first func()
		if quiet {
			first = on // said once sound does go out, not at each try
		} else {
			on()
			logged = true
		}
		said = false
		n := 0
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			n = s.sendAudio(enc.Packets(), track, first)
		}()
		fed := make(chan struct{})
		go func() {
			defer close(fed)
			for {
				pcm, ok := lb.Read()
				if !ok || enc.Write(pcm) != nil {
					return
				}
			}
		}()
		stopped := false
		select {
		case <-p.quit:
			stopped = true
		case <-fed:
		case <-enc.Done():
		}
		lb.Close()
		enc.Stop()
		<-fed
		<-sent
		if stopped {
			return
		}
		if n > 0 {
			retry, quiet = audioRetry, false // this encoder worked
		}
		if err := lb.Err(); err != nil {
			logf("%v; opening the output device again", err)
			if !p.sleep(time.Second) {
				return
			}
			continue
		}
		why := "the encoder ended"
		if msg := enc.Err(); msg != "" {
			why += ": " + firstLines(msg, 2)
		}
		if !failed(why) {
			return
		}
	}
}

// rtpWriter is what sendAudio writes to: the sound track.
type rtpWriter interface{ WriteRTP(*rtp.Packet) error }

// sendAudio writes the encoder's Opus packets to the track, numbered by
// s.aLine, and says how many it wrote. first, if not nil, is called as the
// first of them goes out.
func (s *Session) sendAudio(packets <-chan capture.Packet, track rtpWriter, first func()) int {
	var last uint32 // the encoder's timestamp of the packet before
	n := 0
	for pk := range packets {
		var p rtp.Packet
		if p.Unmarshal(pk.Data) != nil || p.Version != 2 || p.PayloadType != capture.AudioPayloadType {
			continue // not one of the encoder's (an RTCP report, say)
		}
		if n == 0 && first != nil {
			first()
		}
		step := p.Timestamp - last
		last = p.Timestamp
		s.mu.Lock()
		seq, ts, mark := s.aLine.next(pk.At, step, n == 0)
		s.mu.Unlock()
		p.SequenceNumber, p.Timestamp, p.Marker = seq, ts, mark
		_ = track.WriteRTP(&p)
		s.aPackets.Add(1)
		n++
	}
	return n
}

const (
	audioRate  = 48_000 // timestamp units a second
	audioFrame = 960    // timestamp units a packet: 20 ms

	// audioJitter is how much later than its timestamp says a packet may
	// come without counting as the first after a pause. The encoder's
	// packets come in bursts while sound plays on: FFmpeg's raw PCM demuxer
	// reads a tenth of a second at a time, rounded down to a power of two
	// (1<<log2(rate/10) samples, libavformat/pcm.c: 4096, 85 ms at 48 kHz
	// and 93 ms at 44.1 kHz; under 100 ms at any rate) and the loopback
	// hands the sound over every 10 ms, so the 4 or 5 packets of a read
	// come at once, 80 to 110 ms after those of the read before: the first
	// of them up to some 90 ms late by the packet before it, more on a busy
	// PC. A pause shorter than this goes by as delay on the way.
	audioJitter = 150 * time.Millisecond

	// audioGapMax is the longest pause the timestamps move on for, well
	// short of a step that would look like one back (2^31 units, 12 h).
	audioGapMax = time.Hour
)

// audioLine numbers the sound track's packets. Sequence numbers and
// timestamps run on across runs (the app in the background and back, a new
// output device), so that the phone hears one stream. The timestamps also
// keep up with the clock, as RTP's sampling clock does (RFC 3550, 5.1),
// over a pause in a run (nothing plays: the encoder's own stand still) and
// between runs: the phone counts the time between two packets beyond what
// their timestamps say as delay on the way, and a short pause counted so
// would make it hold the sound back for seconds after it.
type audioLine struct {
	seq uint16    // the last sequence number given
	ts  uint32    // the last timestamp given
	at  time.Time // when that packet came from the encoder (zero: none yet)
}

// next numbers a packet that came from the encoder at at: step timestamp
// units after the packet before it in the same run, or the first of a run.
// After a pause the timestamp moves on by the pause, in whole packets, and
// mark is set: the first packet after a silence (RTP's marker bit for
// sound, RFC 3551, 4.1); so is the first of a run.
func (l *audioLine) next(at time.Time, step uint32, first bool) (seq uint16, ts uint32, mark bool) {
	if first {
		step, mark = audioFrame, true
	}
	if !l.at.IsZero() {
		if late := at.Sub(l.at) - time.Duration(step)*time.Second/audioRate; late > audioJitter {
			step += uint32(min(late, audioGapMax)/(audioFrame*time.Second/audioRate)) * audioFrame
			mark = true
		}
	}
	l.seq++
	l.ts += step
	l.at = at
	return l.seq, l.ts, mark
}
