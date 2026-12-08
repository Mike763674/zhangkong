//go:build windows

package host

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"palmdesk/internal/capture"
)

// Which video a phone gets, best first:
//
//  1. H.265, when its answer takes it (palmdesk 0.5.0 and later, whose
//     WebRTC has H.265, on a phone with a hardware H.265 decoder);
//  2. H.264 High profile (see capture.Options.High);
//  3. H.264 baseline, which any phone decodes.
//
// An encoder starts before the phone has answered, so the first time a
// phone connects its first picture is H.264, and an H.265 encoder takes
// over at its first keyframe once the answer takes H.265. That the answer
// took it is remembered (stepH265): the phone's later sessions start with
// H.265, and so does the encoder kept running for it between sessions.
// (Before, every session sent an H.264 key frame and an H.265 one within a
// second, and the phone started two decoders: 37 of 37 sessions on
// 2026-12-06, most of what a look of a few seconds cost.) Should the phone
// one day answer without H.265, the session goes back to H.264 (a third of a
// second later than it would have had its picture).
//
// A step that the phone's decoder cannot take shows up as key frame
// requests that do not stop (trialAsks within trialFor) while the phone
// reports no lost packet, which would explain them: the session then goes
// down a step, and every later session of that phone starts there.
const (
	trialFor  = 20 * time.Second
	trialAsks = 4

	h265PayloadType = 103
	// What palmdesk offers: Main profile, main tier, up to level 6 (any
	// phone screen at 60 fps), as Chrome offers it.
	h265Fmtp = "level-id=180;profile-id=1;tier-flag=0;tx-mode=SRST"
)

// What is known of each phone, as kept in codecFile: steps down the ladder,
// and that its answers take H.265.
const (
	stepNoH265 = "h264"     // could not decode H.265
	stepNoHigh = "baseline" // could not decode H.264 High
	stepH265   = "h265"     // its answer took H.265
)

var codecMu sync.Mutex

func codecFile() string { return filepath.Join(DataDir, "codec-fallbacks.txt") }

// stepsIn reads from codecFile's text what is known of a phone: the steps it
// could not take, and whether its answers took H.265.
func stepsIn(text, phone string) (noH265, noHigh, tookH265 bool) {
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || f[1] != phone {
			continue
		}
		switch f[0] {
		case stepNoH265:
			noH265 = true
		case stepNoHigh:
			noHigh = true
		case stepH265:
			tookH265 = true
		}
	}
	return noH265, noHigh, tookH265
}

func phoneKnown(phone string) (noH265, noHigh, tookH265 bool) {
	codecMu.Lock()
	defer codecMu.Unlock()
	b, err := os.ReadFile(codecFile())
	if err != nil {
		return false, false, false
	}
	return stepsIn(string(b), phone)
}

// phoneSteps reads which steps a phone could not take.
func phoneSteps(phone string) (noH265, noHigh bool) {
	noH265, noHigh, _ = phoneKnown(phone)
	return noH265, noHigh
}

// startsWithH265 reports whether a session of this phone begins with H.265:
// its answers have taken H.265 before, and it has not failed to decode it.
func startsWithH265(phone string) bool {
	noH265, _, took := phoneKnown(phone)
	return took && !noH265
}

// rememberStep notes a step a phone could not take (or, stepH265, that it
// takes H.265).
func rememberStep(step, phone string) error {
	codecMu.Lock()
	defer codecMu.Unlock()
	f, err := os.OpenFile(codecFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(step + " " + phone + "\n")
	return err
}

// videoName says what the session sends now.
func (s *Session) videoNameLocked() string {
	switch {
	case s.codec == capture.CodecH265:
		return "H.265"
	case s.high:
		return "H.264 High"
	}
	return "H.264 baseline"
}

// trialStartLocked starts watching whether the phone decodes what it gets
// now.
func (s *Session) trialStartLocked() {
	s.trialAt, s.trialAsks, s.trialLoss = time.Now(), 0, false
}

// trialLocked counts a key frame request; it reports the step the session
// should go down now ("" for none).
func (s *Session) trialLocked() string {
	if s.trialAt.IsZero() || time.Since(s.trialAt) > trialFor {
		return ""
	}
	s.trialAsks++
	if s.trialAsks < trialAsks || s.trialLoss {
		return ""
	}
	switch {
	case s.codec == capture.CodecH265:
		s.codec = capture.CodecH264
		return stepNoH265
	case s.high:
		s.high = false
		return stepNoHigh
	}
	return ""
}

// chooseCodec looks at the phone's answer: when it took H.265 (and this
// phone has decoded it before or never tried), an H.265 encoder takes over.
func (s *Session) chooseCodec(sender *webrtc.RTPSender) {
	h265 := false
	for _, c := range sender.GetParameters().Codecs {
		if strings.EqualFold(c.MimeType, webrtc.MimeTypeH265) {
			h265 = true
		}
	}
	noH265, _ := phoneSteps(s.phoneID)
	var t *webrtc.TrackLocalStaticRTP
	if h265 && !noH265 {
		var err error
		t, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000, SDPFmtpLine: h265Fmtp}, "video", "palmdesk")
		if err != nil {
			s.log.Printf("video: %v", err)
		}
	}
	if t == nil {
		// H.264 it is. A session that began with H.265 (the phone took it
		// before) goes back: what its encoder has made so far is not sent.
		s.mu.Lock()
		back := s.codec == capture.CodecH265
		if back {
			s.codec = capture.CodecH264
			s.trialStartLocked()
		}
		restart := back && s.videoReady
		s.mu.Unlock()
		switch {
		case !h265:
			s.log.Printf("video: the phone takes H.264 only")
		case noH265:
			s.log.Printf("video: the phone takes H.265 but could not decode it before: H.264")
		}
		if restart {
			s.restartEncoder()
		}
		return
	}
	s.st.addTrack(capture.CodecH265, t, func(t *webrtc.TrackLocalStaticRTP) error { return sender.ReplaceTrack(t) })
	s.mu.Lock()
	already := s.codec == capture.CodecH265
	s.codec = capture.CodecH265
	if !already {
		s.trialStartLocked()
	}
	restart := !already && s.videoReady
	s.mu.Unlock()
	if already {
		s.log.Printf("video: the phone takes H.265 (as before: it began with it)")
		return
	}
	s.log.Printf("video: the phone takes H.265")
	if !startsWithH265(s.phoneID) {
		if err := rememberStep(stepH265, s.phoneID); err != nil {
			s.log.Printf("video: %v", err)
		}
	}
	if restart {
		s.restartEncoder()
	}
}
