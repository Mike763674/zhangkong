//go:build windows

package host

import (
	"encoding/binary"
	"fmt"
	"math"
	"syscall"
	"time"
	"unsafe"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// SoundSelfTest plays a very quiet tone for two seconds on the PC's default
// output and reports what the loopback capture heard of it and how many
// Opus packets the encoder made. Nothing is sent anywhere.
func SoundSelfTest(cfg Config, logf func(string, ...any)) error {
	lb, err := win.OpenLoopback()
	if err != nil {
		return err
	}
	defer lb.Close()
	logf("output device %s: %d Hz, %d channels, %s", lb.Device, lb.Rate, lb.Channels, lb.Format)
	enc, err := capture.StartAudio(cfg.FFmpeg, lb.Format, lb.Rate, lb.Channels, audioBitrate)
	if err != nil {
		return err
	}
	defer enc.Stop()
	playTone(440, 2*time.Second, 0.004)
	var pcm, packets, bytes int
	peak := 0.0
	stop := time.After(3 * time.Second)
	in := make(chan []byte, 64)
	go func() {
		for {
			b, ok := lb.Read()
			if !ok {
				close(in)
				return
			}
			in <- b
		}
	}()
	for {
		select {
		case b, ok := <-in:
			if !ok {
				return fmt.Errorf("the capture ended: %v", lb.Err())
			}
			pcm += len(b)
			if lb.Format == "f32le" {
				for i := 0; i+4 <= len(b); i += 4 {
					if v := math.Abs(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))); v > peak {
						peak = v
					}
				}
			}
			if err := enc.Write(b); err != nil {
				return fmt.Errorf("the encoder ended: %v %s", err, enc.Err())
			}
		case pk, ok := <-enc.Packets():
			if !ok {
				return fmt.Errorf("the encoder ended: %s", enc.Err())
			}
			packets++
			bytes += len(pk.Data)
		case <-stop:
			secs := float64(pcm) / float64(lb.Rate*lb.Channels*4)
			if lb.Format == "s16le" {
				secs *= 2
			}
			logf("heard %.2f s of sound (loudest sample %.4f of full scale); the encoder made %d packets, %d KB", secs, peak, packets, bytes>>10)
			if packets == 0 {
				return fmt.Errorf("no packets came out of the encoder: %s", enc.Err())
			}
			return nil
		}
	}
}

// playTone plays a sine tone on the default output without waiting for it.
func playTone(hz float64, d time.Duration, amp float64) {
	const rate = 48000
	n := int(d.Seconds() * rate)
	wav := make([]byte, 44+n*2)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+n*2))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], rate)
	binary.LittleEndian.PutUint32(wav[28:], rate*2)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(n*2))
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint16(wav[44+i*2:], uint16(int16(amp*32767*math.Sin(2*math.Pi*hz*float64(i)/rate))))
	}
	const sndAsync, sndMemory, sndNoDefault = 0x0001, 0x0004, 0x0002
	toneKeep = wav // it plays from this memory
	syscall.NewLazyDLL("winmm.dll").NewProc("PlaySoundW").Call(uintptr(unsafe.Pointer(&wav[0])), 0, sndAsync|sndMemory|sndNoDefault)
}

var toneKeep []byte
