package capture

import (
	"strings"
	"testing"
)

// What FFmpeg is asked to do, for each way of capturing: the parts that the
// latency measurements depend on.
func TestCaptureArgs(t *testing.T) {
	dda := strings.Join(args(Options{Source: SourceDDA, Adapter: 1, Output: 2, FPS: 60, Bitrate: 16_000_000, GOP: 300, Encoder: "h264_nvenc", High: true}, 5004), " ")
	for _, want := range []string{
		"-init_hw_device d3d11va=dda:1 -filter_hw_device dda",
		"ddagrab=output_idx=2:draw_mouse=0:framerate=120:dup_frames=0,setpts=PTS:strip_fps=1[v]",
		"-fps_mode passthrough -enc_time_base 1:60",
		"-c:v h264_nvenc",
		"-maxrate 16000000",
		"udp://127.0.0.1:5004?pkt_size=1200",
	} {
		if !strings.Contains(dda, want) {
			t.Errorf("Desktop Duplication: %q is missing in\n%s", want, dda)
		}
	}
	if strings.Contains(dda, "gfxcapture") || strings.Contains(dda, ",fps=") {
		t.Errorf("Desktop Duplication: something of the other way is in\n%s", dda)
	}

	// How much one picture may weigh: what its quality needs, within half a
	// second of the ceiling, or (Steady) a sixtieth of a second's worth.
	for _, c := range []struct {
		o    Options
		want string
	}{
		{Options{Bitrate: 16_000_000}, "-rc vbr -cq 23 -b:v 0 -maxrate 16000000 -bufsize 8000000 -g"},
		{Options{Bitrate: 40_000_000}, "-rc vbr -cq 23 -b:v 0 -maxrate 40000000 -bufsize 10000000 -g"},
		{Options{Bitrate: 16_000_000, Steady: true}, "-rc cbr -b:v 16000000 -maxrate 16000000 -bufsize 266666 -ldkfs 3 -g"},
	} {
		c.o.Source, c.o.FPS, c.o.GOP, c.o.Encoder = SourceDDA, 60, 300, "h264_nvenc"
		if got := strings.Join(args(c.o, 5004), " "); !strings.Contains(got, c.want+" ") {
			t.Errorf("bitrate %d, steady %v: %q is missing in\n%s", c.o.Bitrate, c.o.Steady, c.want, got)
		}
	}

	wgc := strings.Join(args(Options{Source: SourceWGC, HMonitor: 0x1234, FPS: 60, Bitrate: 8_000_000, GOP: 300, Encoder: "h264_nvenc", KeyEvery: 0.5}, 5004), " ")
	for _, want := range []string{
		"gfxcapture=hmonitor=4660:capture_cursor=0:max_framerate=60[v]",
		"-force_key_frames expr:gte(t,n_forced*0.5)",
	} {
		if !strings.Contains(wgc, want) {
			t.Errorf("Windows Graphics Capture: %q is missing in\n%s", want, wgc)
		}
	}
	for _, not := range []string{",fps=", "passthrough", "ddagrab", "init_hw_device"} {
		if strings.Contains(wgc, not) {
			t.Errorf("Windows Graphics Capture: %q should not be in\n%s", not, wgc)
		}
	}

	// The software encoder gets the frames in memory, either way.
	mf := strings.Join(args(Options{Source: SourceDDA, FPS: 60, Bitrate: 8_000_000, GOP: 300, Encoder: "h264_mf"}, 5004), " ")
	if !strings.Contains(mf, "strip_fps=1,hwdownload,format=nv12[v]") {
		t.Errorf("h264_mf: no download in\n%s", mf)
	}
}

func TestIsOurs(t *testing.T) {
	for _, o := range []Options{
		{Source: SourceDDA, FPS: 60, Bitrate: 8_000_000, GOP: 300, Encoder: "h264_nvenc"},
		{Source: SourceWGC, HMonitor: 7, FPS: 60, Bitrate: 8_000_000, GOP: 300, Encoder: "h264_nvenc"},
	} {
		if line := strings.Join(args(o, 6000), " "); !isOurs("ffmpeg.exe " + line) {
			t.Errorf("an encoder of ours is not recognised: %s", line)
		}
	}
	if isOurs(`ffmpeg.exe -i in.mp4 -f rtp udp://127.0.0.1:5004`) {
		t.Error("someone else's FFmpeg taken for ours")
	}
}
