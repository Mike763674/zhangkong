//go:build windows

package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// AudioPayloadType is the RTP payload type FFmpeg stamps on the Opus packets.
const AudioPayloadType = 111

// Audio turns PCM into Opus with FFmpeg: what is written comes out as RTP
// packets of 20 ms, 48 kHz stereo.
type Audio struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	conn    *net.UDPConn
	packets chan Packet
	cancel  context.CancelFunc
	once    sync.Once
	done    chan struct{}

	mu     sync.Mutex
	stderr bytes.Buffer
}

// audioArgs is FFmpeg's command line. No RTCP (skip_rtcp): FFmpeg would
// send its reports to the same port as the Opus packets, the first ahead of
// them (see isAudioRTP).
func audioArgs(format string, rate, channels, bitrate, port int) []string {
	return []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-fflags", "nobuffer", "-probesize", "32", "-analyzeduration", "0",
		"-f", format, "-ar", strconv.Itoa(rate), "-ac", strconv.Itoa(channels), "-i", "pipe:0",
		"-c:a", "libopus", "-b:a", strconv.Itoa(bitrate), "-application", "lowdelay", "-frame_duration", "20",
		"-ar", "48000", "-ac", "2",
		"-flush_packets", "1", "-f", "rtp", "-rtpflags", "skip_rtcp", "-payload_type", strconv.Itoa(AudioPayloadType),
		"-sdp_file", os.DevNull, fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1200", port)}
}

// StartAudio launches FFmpeg for PCM of the given format ("f32le", "s16le",
// "s32le"), sample rate and channel count.
func StartAudio(ffmpeg, format string, rate, channels, bitrate int) (*Audio, error) {
	if rate <= 0 || channels <= 0 {
		return nil, errors.New("no sample rate or channels")
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, ffmpeg, audioArgs(format, rate, channels, bitrate, conn.LocalAddr().(*net.UDPAddr).Port)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		conn.Close()
		return nil, err
	}
	a := &Audio{cmd: cmd, in: in, conn: conn, packets: make(chan Packet, 64), cancel: cancel, done: make(chan struct{})}
	cmd.Stderr = &audioErr{a}
	if err := cmd.Start(); err != nil {
		cancel()
		conn.Close()
		return nil, err
	}
	bindToUs(cmd.Process.Pid)
	go func() {
		_ = cmd.Wait()
		a.conn.Close()
		close(a.done)
	}()
	go a.read()
	return a, nil
}

type audioErr struct{ a *Audio }

func (w *audioErr) Write(p []byte) (int, error) {
	w.a.mu.Lock()
	defer w.a.mu.Unlock()
	if w.a.stderr.Len() < 16<<10 {
		w.a.stderr.Write(p)
	}
	return len(p), nil
}

func (a *Audio) read() {
	defer close(a.packets)
	buf := make([]byte, 2000)
	var from *net.UDPAddr
	for {
		n, addr, err := a.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		// Only Opus packets (no RTCP), and only from the socket the first
		// one came from: FFmpeg's.
		if !isAudioRTP(buf[:n]) {
			continue
		}
		if from == nil {
			from = addr
		} else if addr.Port != from.Port {
			continue
		}
		pk := Packet{Data: append([]byte(nil), buf[:n]...), At: time.Now()}
		select {
		case a.packets <- pk:
		default: // nobody takes them: sound is not kept for later
		}
	}
}

// isAudioRTP reports whether b is an RTP packet of AudioPayloadType. An
// RTCP sender report passes for RTP with a parser that does not look (its
// type, 200, reads as marker and payload type 72).
func isAudioRTP(b []byte) bool {
	return len(b) >= 12 && b[0]>>6 == 2 && b[1]&0x7f == AudioPayloadType
}

// Write hands FFmpeg more PCM.
func (a *Audio) Write(pcm []byte) error {
	_, err := a.in.Write(pcm)
	return err
}

// Packets gives the Opus RTP packets until Stop or failure.
func (a *Audio) Packets() <-chan Packet { return a.packets }

// Done is closed when FFmpeg has ended.
func (a *Audio) Done() <-chan struct{} { return a.done }

// Err is what FFmpeg said on its way out.
func (a *Audio) Err() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stderr.String()
}

// Stop ends FFmpeg.
func (a *Audio) Stop() {
	a.once.Do(func() {
		_ = a.in.Close()
		a.cancel()
	})
}
