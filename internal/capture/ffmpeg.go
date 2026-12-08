// Package capture records a monitor with FFmpeg (Desktop Duplication or
// Windows Graphics Capture + hardware H.264/H.265) and hands over its RTP
// packets.
//
// FFmpeg packetizes the stream itself and sends it to a loopback UDP port.
// The RTP marker bit closes each picture, so a frame can be forwarded the
// moment its last packet arrives (a raw H.264 pipe only shows where a frame
// ends when the next one begins, one frame later).
//
// How long a change on screen takes to leave FFmpeg's filter graph was
// measured on 2026-12-05 (FFmpeg 8.1, the virtual display, a 64x64 window
// stepping through shades; medians, other things on screen changing about
// ten times a second):
//
//	source                          steady motion   a change now and then
//	gfxcapture,fps=60 (as it was)   95 ms           183 ms
//	gfxcapture                      27 ms           64 ms
//	ddagrab, on change only         26 ms           61 ms
//
// The fps filter held frames back (five of them in steady motion) and made
// up missing ones in bursts that the encoder had to work through before the
// fresh picture. Without it both sources are a frame behind the screen:
// the virtual display hands a picture on only when the next one is composed
// (so the last change before the screen falls still waits for the next
// thing to change, anywhere on screen).
//
// Desktop Duplication is used because it gives frames only when the screen
// changes, with their own timing: nothing is repeated to fill a frame rate
// (FFmpeg does that for Windows Graphics Capture, in bursts after every
// pause), a still screen costs no encoding and no traffic, and a new
// encoder has its first picture at once.
package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// PayloadType is the RTP payload type FFmpeg is told to use.
const PayloadType = 102

// The codecs an encoder writes.
const (
	CodecH264 = "h264"
	CodecH265 = "h265"
)

// How the screen is captured.
const (
	// SourceDDA is Desktop Duplication (FFmpeg's ddagrab): a picture the
	// moment the desktop shows one, none while the screen is still.
	SourceDDA = "dda"
	// SourceWGC is Windows Graphics Capture (FFmpeg's gfxcapture), the way
	// back where Desktop Duplication does not start: one frame later, and
	// FFmpeg fills the stream up to FPS with repeats.
	SourceWGC = "wgc"
)

// isH264Only reports whether an encoder (FFmpeg name) can only write H.264
// here: all but NVENC.
func isH264Only(encoder string) bool {
	return encoder == "h264_amf" || encoder == "h264_qsv" || encoder == "h264_mf"
}

type Options struct {
	FFmpeg   string  // path to ffmpeg.exe
	HMonitor uintptr // monitor to capture
	FPS      int

	// Source is SourceDDA or SourceWGC (the default). Desktop Duplication
	// names the monitor by its graphics adapter and output number
	// (win.DXGIOutputOf).
	Source  string
	Adapter int
	Output  int

	Bitrate int    // bits per second
	GOP     int    // frames between keyframes
	Encoder string // h264_nvenc, h264_amf, h264_qsv or h264_mf

	// High makes NVENC write H.264 High profile (CABAC, 8x8 transform)
	// instead of baseline: sharper at the same bitrate. Decoders read the
	// profile from the stream; the SDP still offers baseline, which every
	// phone accepts.
	High bool

	// Codec is CodecH264 (the default) or CodecH265. H.265 needs NVENC;
	// the other encoders write H.264 whatever it says.
	Codec string

	// KeyEvery forces a keyframe this often (seconds). A standby encoder
	// nobody watches uses it, so the picture can start from a recent
	// keyframe the moment someone does.
	KeyEvery float64

	// Steady makes NVENC keep every picture to its share of the bitrate,
	// 1/FPS of a second's worth, and a key frame to three times that
	// (constant bit rate with a buffer of one picture), where otherwise a
	// picture that changes all over may take what its quality needs, up to
	// half a second's worth. For a line that drops bursts: see
	// host.steadyFor.
	Steady bool
}

// Packet is one RTP packet as FFmpeg sent it.
type Packet struct {
	Data []byte // header and payload
	At   time.Time
}

type Encoder struct {
	cmd     *exec.Cmd
	conn    *net.UDPConn
	codec   string
	source  string
	fps     int
	packets chan Packet
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	stderr  bytes.Buffer
	err     error
}

// Region is a part of the monitor (of MonW x MonH pixels) to capture
// instead of all of it.
type Region struct{ X, Y, W, H, MonW, MonH int }

// source is the capturing part of FFmpeg's command line: options that go
// first, the filter graph's source (of a region of the monitor, if given),
// and output options about frame timing.
func source(o Options, r *Region) (pre []string, graph string, timing []string) {
	if o.Source == SourceDDA {
		// ddagrab waits for its next time slot before it looks for a
		// picture, and FFmpeg's sleep on Windows is coarse (up to 15 ms
		// late): asked for twice the screen's rate it is always behind its
		// slots and takes each picture as the desktop presents it. It then
		// says 2xFPS, which would halve the encoder's bitrate ceiling (the
		// encoder counts in frames) and raise the stream's level: setpts
		// drops that rate, and the encoder's time base of 1/FPS says FPS
		// instead. Frames pass with their own timing (passthrough): nothing
		// is repeated, nothing dropped.
		pre = []string{"-init_hw_device", fmt.Sprintf("d3d11va=dda:%d", o.Adapter), "-filter_hw_device", "dda"}
		graph = fmt.Sprintf("ddagrab=output_idx=%d:draw_mouse=0:framerate=%d:dup_frames=0", o.Output, 2*o.FPS)
		if r != nil {
			graph += fmt.Sprintf(":video_size=%dx%d:offset_x=%d:offset_y=%d", r.W, r.H, r.X, r.Y)
		}
		graph += ",setpts=PTS:strip_fps=1"
		return pre, graph, []string{"-fps_mode", "passthrough", "-enc_time_base", fmt.Sprintf("1:%d", o.FPS)}
	}
	// No fps filter (it held frames back): FFmpeg keeps the stream at FPS
	// itself by repeating frames.
	graph = fmt.Sprintf("gfxcapture=hmonitor=%d:capture_cursor=0:max_framerate=%d", o.HMonitor, o.FPS)
	if r != nil {
		graph += fmt.Sprintf(":crop_left=%d:crop_top=%d:crop_right=%d:crop_bottom=%d", r.X, r.Y, r.MonW-r.X-r.W, r.MonH-r.Y-r.H)
	}
	return nil, graph, nil
}

// RawArgs is FFmpeg's command line for capturing a region of the monitor
// the way an encoder would and writing its frames as they come, as raw BGRA
// pictures, to standard output: for measuring how long a change on screen
// takes to come out (host.LatencySelfTest).
func RawArgs(o Options, r Region) []string {
	if o.FPS <= 0 {
		o.FPS = 60
	}
	pre, graph, _ := source(o, &r)
	a := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin"}, pre...)
	return append(a, "-filter_complex", graph+",hwdownload,format=bgra[v]", "-map", "[v]",
		"-f", "rawvideo", "-fps_mode", "passthrough", "-flush_packets", "1", "pipe:1")
}

func args(o Options, port int) []string {
	a := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	pre, src, timing := source(o, nil)
	a = append(a, pre...)
	if o.Encoder == "h264_mf" {
		src += ",hwdownload,format=nv12"
	}
	a = append(a, "-filter_complex", src+"[v]", "-map", "[v]")
	a = append(a, timing...)
	br := strconv.Itoa(o.Bitrate)
	buf := strconv.Itoa(o.Bitrate / 2)
	g := strconv.Itoa(o.GOP)
	switch o.Encoder {
	case "h264_amf":
		a = append(a, "-c:v", "h264_amf", "-usage", "ultralowlatency", "-profile:v", "constrained_baseline",
			"-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf, "-g", g, "-bf", "0")
	case "h264_qsv":
		a = append(a, "-c:v", "h264_qsv", "-preset", "veryfast", "-profile:v", "baseline", "-low_delay_brc", "1",
			"-b:v", br, "-maxrate", br, "-bufsize", buf, "-g", g, "-bf", "0")
	case "h264_mf":
		a = append(a, "-c:v", "h264_mf", "-rate_control", "cbr", "-scenario", "display_remoting",
			"-b:v", br, "-g", g, "-bf", "0")
	default:
		// Constant-quality VBR capped at the bitrate: a still screen costs
		// almost nothing, text stays sharp when it changes. Preset p4, not
		// p1: a fast scroll of text on a 6.7-megapixel screen measured luma
		// SSIM 0.928 instead of 0.906 at 8 Mbit/s (0.994 at 40), for
		// ~2 ms more per frame. High profile with a quarter-resolution
		// first pass: at a 16 Mbit/s ceiling 0.986 using 10.4 Mbit/s,
		// where baseline gave 0.971 using 14.8. The buffer stays at most
		// 10 Mbit, so a high ceiling does not allow key frames that take
		// long to send.
		// H.265 (Main): at the same ceilings it measured as sharp or sharper
		// on about two thirds of the bits (16 Mbit/s: 0.981 using 6.7).
		nbuf := strconv.Itoa(min(o.Bitrate/2, 10_000_000))
		codec, profile := "h264_nvenc", []string{"-profile:v", "baseline"}
		switch {
		case o.Codec == CodecH265:
			codec, profile = "hevc_nvenc", []string{"-profile:v", "main", "-multipass", "qres"}
		case o.High:
			profile = []string{"-profile:v", "high", "-multipass", "qres"}
		}
		a = append(a, "-c:v", codec, "-preset", "p4", "-tune", "ull")
		a = append(a, profile...)
		if o.Steady {
			// A buffer of one picture: NVENC then holds each picture to it
			// (with constant quality it does not: the same clip, a terminal
			// scrolling a screenful a picture, gave pictures of 60 KB at a
			// 16 Mbit/s ceiling whatever the buffer, and 30 KB this way, at
			// SSIM 0.975 instead of 0.992 while it moves and 0.993 instead
			// of 0.990 three pictures after it stops). ldkfs lets a key
			// frame be three pictures' worth, so that a first picture is
			// readable (SSIM 0.96 instead of 0.89).
			one := strconv.Itoa(max(o.Bitrate/o.FPS, 1))
			a = append(a, "-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", one, "-ldkfs", "3")
		} else {
			a = append(a, "-rc", "vbr", "-cq", "23", "-b:v", "0", "-maxrate", br, "-bufsize", nbuf)
		}
		a = append(a, "-g", g, "-bf", "0", "-zerolatency", "1", "-delay", "0", "-forced-idr", "1")
	}
	if o.KeyEvery > 0 {
		a = append(a, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%g)", o.KeyEvery))
	}
	return append(a, "-f", "rtp", "-rtpflags", "skip_rtcp", "-payload_type", strconv.Itoa(PayloadType),
		"-sdp_file", os.DevNull, fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1200", port))
}

// Start launches FFmpeg. Packets arrive on Packets() until Stop or failure.
func Start(o Options) (*Encoder, error) {
	if o.FPS <= 0 {
		o.FPS = 60
	}
	if o.GOP <= 0 {
		o.GOP = o.FPS * 2
	}
	if o.Bitrate <= 0 {
		o.Bitrate = 6_000_000
	}
	if o.Codec != CodecH265 || isH264Only(o.Encoder) {
		o.Codec = CodecH264
	}
	if o.Source != SourceDDA {
		o.Source = SourceWGC
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadBuffer(8 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, o.FFmpeg, args(o, conn.LocalAddr().(*net.UDPAddr).Port)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	e := &Encoder{cmd: cmd, conn: conn, codec: o.Codec, source: o.Source, fps: o.FPS, packets: make(chan Packet, 256), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	cmd.Stderr = &lockedWriter{e: e}
	if err := cmd.Start(); err != nil {
		cancel()
		conn.Close()
		return nil, err
	}
	bindToUs(cmd.Process.Pid)
	go e.wait()
	go e.read()
	return e, nil
}

type lockedWriter struct{ e *Encoder }

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.e.mu.Lock()
	defer w.e.mu.Unlock()
	if w.e.stderr.Len() < 64<<10 {
		w.e.stderr.Write(p)
	}
	return len(p), nil
}

// Codec is what the encoder writes: CodecH264 or CodecH265.
func (e *Encoder) Codec() string { return e.codec }

// Source is how the encoder captures the screen: SourceDDA or SourceWGC.
func (e *Encoder) Source() string { return e.source }

// FPS is the most pictures a second the encoder was set up for.
func (e *Encoder) FPS() int { return e.fps }

// Packets delivers FFmpeg's RTP packets; it is closed when FFmpeg exits.
func (e *Encoder) Packets() <-chan Packet { return e.packets }

// Done is closed when FFmpeg has exited and every packet was delivered.
func (e *Encoder) Done() <-chan struct{} { return e.done }

// Err returns why FFmpeg exited (with its error output), if it failed.
func (e *Encoder) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

func (e *Encoder) Stop() {
	e.cancel()
	<-e.done
}

// wait records how FFmpeg ended and closes the socket, which ends read.
func (e *Encoder) wait() {
	werr := e.cmd.Wait()
	e.mu.Lock()
	if e.ctx.Err() == nil {
		msg := strings.TrimSpace(e.stderr.String())
		if werr == nil {
			werr = errors.New("exited")
		}
		e.err = fmt.Errorf("ffmpeg: %v: %s", werr, msg)
	}
	e.mu.Unlock()
	e.conn.Close()
}

func (e *Encoder) read() {
	defer close(e.done)
	defer close(e.packets)
	defer e.cancel() // after a crash too, so the closer below exits
	go func() { <-e.ctx.Done(); e.conn.Close() }()
	buf := make([]byte, 2048)
	var from *net.UDPAddr
	for {
		n, addr, err := e.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		// Only FFmpeg's own socket, and only RTP video (not RTCP).
		if from == nil {
			from = addr
		} else if addr.Port != from.Port {
			continue
		}
		if n < 12 || buf[0]>>6 != 2 || buf[1]&0x7f != PayloadType {
			continue
		}
		p := make([]byte, n)
		copy(p, buf[:n])
		select {
		case e.packets <- Packet{Data: p, At: time.Now()}:
		case <-e.ctx.Done():
			return
		}
	}
}

// Payload returns the RTP payload of a packet.
func Payload(pkt []byte) []byte {
	if len(pkt) < 12 {
		return nil
	}
	off := 12 + 4*int(pkt[0]&0x0f)
	if pkt[0]&0x10 != 0 && len(pkt) >= off+4 {
		off += 4 + 4*(int(pkt[off+2])<<8|int(pkt[off+3]))
	}
	if pad := pkt[0]&0x20 != 0; pad && len(pkt) > off {
		n := len(pkt) - int(pkt[len(pkt)-1])
		if n < off {
			return nil
		}
		return pkt[off:n]
	}
	if off > len(pkt) {
		return nil
	}
	return pkt[off:]
}

// StartsKeyframe reports whether an H.264 RTP payload begins a keyframe: an
// IDR slice or the SPS sent ahead of one.
func StartsKeyframe(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	switch t := p[0] & 0x1f; t {
	case 5, 7:
		return true
	case 24: // STAP-A
		for i := 1; i+2 < len(p); {
			n := int(p[i])<<8 | int(p[i+1])
			i += 2
			if i < len(p) && (p[i]&0x1f == 5 || p[i]&0x1f == 7) {
				return true
			}
			i += n
		}
	case 28: // FU-A
		return len(p) > 1 && p[1]&0x80 != 0 && p[1]&0x1f == 5
	}
	return false
}

// KeyframeStart reports whether an RTP payload of the codec begins a
// keyframe (StartsKeyframe for H.264).
func KeyframeStart(codec string, p []byte) bool {
	if codec == CodecH265 {
		return startsKeyframeH265(p)
	}
	return StartsKeyframe(p)
}

// startsKeyframeH265 reports whether an H.265 RTP payload (RFC 7798, no
// DONL) begins a keyframe: an IRAP slice (BLA, IDR, CRA) or the VPS or SPS
// sent ahead of one, as a single NAL unit, inside an aggregation packet
// (48), or at the start of a fragmentation unit (49).
func startsKeyframeH265(p []byte) bool {
	if len(p) < 2 {
		return false
	}
	key := func(t byte) bool { return (t >= 16 && t <= 21) || t == 32 || t == 33 }
	switch t := (p[0] >> 1) & 0x3f; t {
	case 48:
		for i := 2; i+2 < len(p); {
			n := int(p[i])<<8 | int(p[i+1])
			i += 2
			if i < len(p) && key((p[i]>>1)&0x3f) {
				return true
			}
			i += n
		}
		return false
	case 49:
		return len(p) > 2 && p[2]&0x80 != 0 && key(p[2]&0x3f)
	default:
		return key(t)
	}
}
