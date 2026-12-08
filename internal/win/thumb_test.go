//go:build windows

package win

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"testing"
	"time"
	"unsafe"
)

// thumbAllCopied is how thumbnails were made until 2026-12-06: the whole
// window copied out and averaged here pixel by pixel. Kept to compare.
func thumbAllCopied(id uint64, maxW int) ([]byte, error) {
	hwnd := uintptr(id)
	var r RECT
	if ok, _, _ := pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return nil, errors.New("no window rect")
	}
	w, h := int(r.W()), int(r.H())
	if w < 16 || h < 16 {
		return nil, errors.New("bad window size")
	}
	sdc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, sdc)
	mdc, _, _ := pCreateCompatibleDC.Call(sdc)
	defer pDeleteDC.Call(mdc)
	hbm, _, _ := pCreateCompatibleBitmap.Call(sdc, uintptr(w), uintptr(h))
	defer pDeleteObject.Call(hbm)
	old, _, _ := pSelectObject.Call(mdc, hbm)
	pPrintWindow.Call(hwnd, mdc, 2)
	pSelectObject.Call(mdc, old)
	img, err := bitmapImage(hbm, false)
	if err != nil {
		return nil, err
	}
	src := img.(*image.RGBA)
	dw := maxW
	dh := max(h*dw/w, 1)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*h/dh, max((y+1)*h/dh, y*h/dh+1)
		for x := 0; x < dw; x++ {
			x0, x1 := x*w/dw, max((x+1)*w/dw, x*w/dw+1)
			var rr, gg, bb, n uint32
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					i := yy*src.Stride + xx*4
					rr += uint32(src.Pix[i])
					gg += uint32(src.Pix[i+1])
					bb += uint32(src.Pix[i+2])
					n++
				}
			}
			o := y*dst.Stride + x*4
			dst.Pix[o], dst.Pix[o+1], dst.Pix[o+2], dst.Pix[o+3] = uint8(rr/n), uint8(gg/n), uint8(bb/n), 255
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, dst, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// The thumbnails of the windows that are open now, the old way and the new:
// both must give a picture, and the times are printed (go test -v).
func TestWindowThumbs(t *testing.T) {
	var oldAll, newAll time.Duration
	n := 0
	for _, w := range TopWindows() {
		if v, _, _ := pIsIconic.Call(uintptr(w.ID)); v != 0 {
			continue
		}
		t0 := time.Now()
		a, errA := thumbAllCopied(w.ID, 360)
		t1 := time.Now()
		b, errB := WindowThumb(w.ID, 360)
		t2 := time.Now()
		if errA != nil || errB != nil {
			continue
		}
		ia, _, e1 := image.DecodeConfig(bytes.NewReader(a))
		ib, _, e2 := image.DecodeConfig(bytes.NewReader(b))
		if e1 != nil || e2 != nil || ia.Width != ib.Width || absInt(ia.Height-ib.Height) > 1 {
			t.Errorf("%q: the old way gave %dx%d (%v), the new %dx%d (%v)", w.Title, ia.Width, ia.Height, e1, ib.Width, ib.Height, e2)
		}
		var r RECT
		pGetWindowRect.Call(uintptr(w.ID), uintptr(unsafe.Pointer(&r)))
		t.Logf("%4dx%-4d  all copied %4d ms (%2d KB)   shrunk by Windows %4d ms (%2d KB)", r.W(), r.H(), t1.Sub(t0).Milliseconds(), len(a)>>10, t2.Sub(t1).Milliseconds(), len(b)>>10)
		oldAll += t1.Sub(t0)
		newAll += t2.Sub(t1)
		n++
	}
	if n > 0 {
		t.Logf("%d windows: %d ms the old way, %d ms the new", n, oldAll.Milliseconds(), newAll.Milliseconds())
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
