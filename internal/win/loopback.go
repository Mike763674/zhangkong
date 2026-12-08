//go:build windows

package win

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Loopback reads what the PC plays on its default output device, as the
// device's own mix (WASAPI loopback capture): nothing is changed about what
// plays, and nothing comes while nothing plays.
type Loopback struct {
	// Format of the samples Read gives: "f32le", "s16le" or "s32le", at
	// Rate Hz with Channels channels.
	Format   string
	Rate     int
	Channels int
	Device   string // the device's id, for telling a change of default device

	frame   int // bytes per frame (all channels)
	data    chan []byte
	quit    chan struct{}
	once    sync.Once
	err     error
	errOnce sync.Once
	done    chan struct{}
}

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidMMDeviceEnumerator   = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidAudioClient          = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidAudioCaptureClient   = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	subtypeIEEEFloat        = windows.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	subtypePCM              = windows.GUID{Data1: 0x00000001, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

// subFormatOf reads the SubFormat of a WAVEFORMATEXTENSIBLE: the C struct
// is packed, its WAVEFORMATEX part 18 bytes, then the valid bits (2), the
// channel mask (4) and the format's GUID at byte 24.
func subFormatOf(wf uintptr) windows.GUID {
	return *(*windows.GUID)(unsafe.Pointer(wf + 24))
}

// OpenLoopback starts capturing the default output device. Read gives the
// sound in pieces of about 10 ms while something plays.
func OpenLoopback() (*Loopback, error) {
	l := &Loopback{data: make(chan []byte, 64), quit: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error, 1)
	go l.run(ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	return l, nil
}

// Read waits for the next piece of sound. ok is false when the capture has
// ended (Close, or the device went away: see Err).
func (l *Loopback) Read() (pcm []byte, ok bool) {
	select {
	case b, ok := <-l.data:
		return b, ok
	case <-l.quit:
		return nil, false
	}
}

// Err says why the capture ended by itself (nil after Close).
func (l *Loopback) Err() error { return l.err }

// Close ends the capture.
func (l *Loopback) Close() {
	l.once.Do(func() { close(l.quit) })
	<-l.done
}

func (l *Loopback) fail(err error) {
	l.errOnce.Do(func() { l.err = err })
}

func (l *Loopback) run(ready chan<- error) {
	defer close(l.done)
	defer close(l.data)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const coinitMultithreaded = 0
	if hr, _, _ := pCoInitializeEx.Call(0, coinitMultithreaded); int32(hr) >= 0 {
		defer ole32.NewProc("CoUninitialize").Call()
	}
	var enum, dev, client, capture uintptr
	defer func() {
		comRelease(capture)
		comRelease(client)
		comRelease(dev)
		comRelease(enum)
	}()
	const clsctxAllServers = 23
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAllServers, uintptr(unsafe.Pointer(&iidMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum))); int32(hr) < 0 || enum == 0 {
		ready <- fmt.Errorf("audio devices: %#x", uint32(hr))
		return
	}
	// IMMDeviceEnumerator::GetDefaultAudioEndpoint(eRender, eConsole).
	if hr := comCall(enum, 4, 0, 0, uintptr(unsafe.Pointer(&dev))); int32(hr) < 0 || dev == 0 {
		ready <- errors.New("this PC has no output device to play sound on")
		return
	}
	l.Device = deviceID(dev)
	// IMMDevice::Activate(IAudioClient).
	if hr := comCall(dev, 3, uintptr(unsafe.Pointer(&iidAudioClient)), clsctxAllServers, 0, uintptr(unsafe.Pointer(&client))); int32(hr) < 0 || client == 0 {
		ready <- fmt.Errorf("audio client: %#x", uint32(hr))
		return
	}
	var wf uintptr
	if hr := comCall(client, 8, uintptr(unsafe.Pointer(&wf))); int32(hr) < 0 || wf == 0 { // GetMixFormat
		ready <- fmt.Errorf("mix format: %#x", uint32(hr))
		return
	}
	defer pCoTaskMemFree.Call(wf)
	f := (*waveFormatEx)(unsafe.Pointer(wf))
	float := f.FormatTag == 3
	if f.FormatTag == 0xFFFE && f.Size >= 22 {
		sub := subFormatOf(wf)
		float = sub == subtypeIEEEFloat
		if !float && sub != subtypePCM {
			ready <- errors.New("the output device's sample format is neither float nor PCM")
			return
		}
	}
	switch {
	case float && f.BitsPerSample == 32:
		l.Format = "f32le"
	case !float && f.BitsPerSample == 16:
		l.Format = "s16le"
	case !float && f.BitsPerSample == 32:
		l.Format = "s32le"
	default:
		ready <- fmt.Errorf("the output device's sample format (%d bits, float %v) is not one this reads", f.BitsPerSample, float)
		return
	}
	l.Rate, l.Channels, l.frame = int(f.SamplesPerSec), int(f.Channels), int(f.BlockAlign)
	// IAudioClient::Initialize(shared, loopback, 200 ms buffer).
	const shared, loopback = 0, 0x00020000
	if hr := comCall(client, 3, shared, loopback, 2_000_000, 0, wf, 0); int32(hr) < 0 {
		ready <- fmt.Errorf("loopback capture: %#x", uint32(hr))
		return
	}
	if hr := comCall(client, 14, uintptr(unsafe.Pointer(&iidAudioCaptureClient)), uintptr(unsafe.Pointer(&capture))); int32(hr) < 0 || capture == 0 { // GetService
		ready <- fmt.Errorf("capture client: %#x", uint32(hr))
		return
	}
	if hr := comCall(client, 10); int32(hr) < 0 { // Start
		ready <- fmt.Errorf("starting the capture: %#x", uint32(hr))
		return
	}
	defer comCall(client, 11) // Stop
	ready <- nil
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	// The capture stays on the device it was opened on. When another device
	// becomes the default output (headphones plugged in, another one picked)
	// and this one stays, the sound goes there and this capture just gets
	// nothing. So the default is looked at every second, and when it is
	// another device the capture ends (Err says why), to be opened again.
	looked := time.Now()
	for {
		select {
		case <-l.quit:
			return
		case <-tick.C:
		}
		if time.Since(looked) >= time.Second {
			looked = time.Now()
			if outputChanged(l.Device, defaultOutput(enum)) {
				l.fail(errors.New("the default output device changed"))
				return
			}
		}
		for {
			var n uint32
			if hr := comCall(capture, 5, uintptr(unsafe.Pointer(&n))); int32(hr) < 0 { // GetNextPacketSize
				l.fail(fmt.Errorf("the output device went away (%#x)", uint32(hr)))
				return
			}
			if n == 0 {
				break
			}
			var data uintptr
			var frames, flags uint32
			if hr := comCall(capture, 3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0); int32(hr) < 0 { // GetBuffer
				l.fail(fmt.Errorf("the output device went away (%#x)", uint32(hr)))
				return
			}
			size := int(frames) * l.frame
			b := make([]byte, size)
			const silent = 2
			if flags&silent == 0 && data != 0 && size > 0 {
				copy(b, unsafe.Slice((*byte)(unsafe.Pointer(data)), size))
			}
			comCall(capture, 4, uintptr(frames)) // ReleaseBuffer
			if size == 0 {
				continue
			}
			select {
			case l.data <- b:
			case <-l.quit:
				return
			default:
				// Nobody reads fast enough: this piece is dropped rather than
				// let the sound fall behind.
			}
		}
	}
}

// deviceID is an audio device's id (IMMDevice::GetId; "" when it gives none).
func deviceID(dev uintptr) string {
	var idp uintptr
	if hr := comCall(dev, 5, uintptr(unsafe.Pointer(&idp))); int32(hr) < 0 {
		return ""
	}
	return coString(idp)
}

// defaultOutput is the id of the default output device now ("" when there
// is none, or it is not known).
func defaultOutput(enum uintptr) string {
	var dev uintptr
	// IMMDeviceEnumerator::GetDefaultAudioEndpoint(eRender, eConsole).
	if hr := comCall(enum, 4, 0, 0, uintptr(unsafe.Pointer(&dev))); int32(hr) < 0 || dev == 0 {
		return ""
	}
	defer comRelease(dev)
	return deviceID(dev)
}

// outputChanged reports whether the default output device now is another
// than the one the capture was opened on; not when either is not known.
func outputChanged(opened, now string) bool {
	return opened != "" && now != "" && now != opened
}
