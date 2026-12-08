//go:build windows

package host

import (
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/pion/webrtc/v4"
)

// Sending on the control channel (see sendCtrl in session.go).

// errCtrlClosed: the control channel is not open (not yet, or no more), or
// the session ended.
var errCtrlClosed = errors.New("the control channel is not open")

// ctrlFailLogs is how many messages that could not be sent a session logs.
const ctrlFailLogs = 5

// sendCtrlRaw is sendCtrl for a message of type t made already.
func (s *Session) sendCtrlRaw(t string, b []byte) error {
	s.mu.Lock()
	dc := s.ctrl
	s.mu.Unlock()
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return errCtrlClosed
	}
	if err := dc.SendText(string(b)); err != nil {
		if errors.Is(err, io.ErrClosedPipe) {
			return errCtrlClosed // closed just now
		}
		s.ctrlFailed(t, len(b), err)
		return err
	}
	return nil
}

// ctrlFailed logs a message of type t that could not be sent (the first
// ctrlFailLogs in a session; a channel on its way out can fail many).
func (s *Session) ctrlFailed(t string, size int, err error) {
	s.mu.Lock()
	s.ctrlFails++
	n := s.ctrlFails
	s.mu.Unlock()
	switch {
	case n <= ctrlFailLogs:
		s.log.Printf("control channel: %q (%d bytes) not sent: %v", t, size, err)
	case n == ctrlFailLogs+1:
		s.log.Printf("control channel: more messages not sent, not logged")
	}
}

// ctrlType is the type ("t") of a message for sendCtrl, for the log.
func ctrlType(v any) string {
	if m, ok := v.(map[string]any); ok {
		if t, ok := m["t"].(string); ok {
			return t
		}
	}
	return "?"
}

// ctrlLimit is the most bytes one message to the phone may take: what its
// WebRTC said it takes (256 KiB on Android; pion refuses to send more), less
// a little room. 64 KiB when it said nothing, as WebRTC has it, or while
// the connection is not up.
func ctrlLimit(pc *webrtc.PeerConnection) int {
	var most uint32
	if pc != nil {
		if t := pc.SCTP(); t != nil {
			most = t.GetCapabilities().MaxMessageSize
		}
	}
	return ctrlLimitOf(most)
}

func ctrlLimitOf(most uint32) int {
	if most == 0 {
		most = 65535
	}
	return int(most - most/32)
}

// A bulk sender (icons, thumbnails, the lists of apps and windows, a copy's
// text) sends nothing more while over ctrlBulkHigh bytes wait on the
// control channel, not yet acknowledged by the phone, and goes on once that
// is down to ctrlBulkLow. The channel keeps the order: what the phone needs
// at once (pongs, the pointer, the keyboard) waits behind no more than that
// and one message, also over a slow relay, and the bulk still goes as fast
// as the line takes it.
const (
	ctrlBulkHigh = 64 << 10
	ctrlBulkLow  = 32 << 10
)

// errOvertaken: a bulk message was not sent, what it says being out of
// date by the time the channel had room for it (see sendBulkRaw).
var errOvertaken = errors.New("overtaken while waiting to be sent")

// sendBulk is sendCtrl for a bulk sender, see ctrlBulkHigh.
func (s *Session) sendBulk(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		s.ctrlFailed(ctrlType(v), 0, err)
		return err
	}
	return s.sendBulkRaw(ctrlType(v), func() []byte { return b })
}

// sendBulkRaw is sendBulk for a message of type t that msg makes. It waits,
// one bulk message at a time, until the channel has room, or the session
// or the channel ends (errCtrlClosed): as long as the phone does not
// acknowledge (a phone that froze the app in the background, minutes).
// So never where the phone's input is handled (onCtrl): that would wait too.
// msg is called once there is room, right before sending, so that what the
// message says is as of then: messages sent meanwhile without waiting
// (sendCtrl) go before it, and may have made it out of date, which msg
// says with nil (it is dropped: errOvertaken); and time went by (how long
// ago a copy was made, see pcCopied). msg is called with bulkMu held, and
// may take mu.
func (s *Session) sendBulkRaw(t string, msg func() []byte) error {
	s.bulkMu.Lock()
	defer s.bulkMu.Unlock()
	s.mu.Lock()
	dc := s.ctrl
	s.mu.Unlock()
	if dc == nil {
		return errCtrlClosed
	}
	s.bulkOnce.Do(func() {
		// The session's one control channel (Run makes it before anything
		// is sent): no one else waits for its buffered amount.
		low := make(chan struct{}, 1)
		s.bulkLow = low
		dc.SetBufferedAmountLowThreshold(ctrlBulkLow)
		dc.OnBufferedAmountLow(func() {
			select {
			case low <- struct{}{}:
			default:
			}
		})
	})
	if err := waitRoom(dc, s.bulkLow, s.done, ctrlBulkHigh); err != nil {
		return err
	}
	b := msg()
	if b == nil {
		return errOvertaken
	}
	return s.sendCtrlRaw(t, b)
}

// buffered is what waitRoom needs of a data channel.
type buffered interface {
	BufferedAmount() uint64
	ReadyState() webrtc.DataChannelState
}

// roomRecheck is how often waitRoom looks again by itself.
var roomRecheck = 250 * time.Millisecond

// waitRoom waits until no more than high bytes wait on dc, woken when they
// fell to its low threshold (low) or, should that word be missed, every
// roomRecheck; errCtrlClosed when done is closed or dc closes.
func waitRoom(dc buffered, low <-chan struct{}, done <-chan struct{}, high uint64) error {
	for dc.BufferedAmount() > high {
		if dc.ReadyState() != webrtc.DataChannelStateOpen {
			return errCtrlClosed
		}
		t := time.NewTimer(roomRecheck)
		select {
		case <-done:
			t.Stop()
			return errCtrlClosed
		case <-low:
		case <-t.C:
		}
		t.Stop()
	}
	select {
	case <-done:
		return errCtrlClosed
	default:
		return nil
	}
}
