//go:build windows

package win

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Where a monitor sits in DXGI's lists: Desktop Duplication (FFmpeg's
// ddagrab) names the screen to capture by graphics adapter and output
// number, not by monitor handle.

var (
	dxgi                = windows.NewLazySystemDLL("dxgi.dll")
	pCreateDXGIFactory1 = dxgi.NewProc("CreateDXGIFactory1")

	iidDXGIFactory1 = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

const (
	// Vtable slots: IDXGIFactory, IDXGIAdapter, IDXGIOutput.
	dxgiFactoryEnumAdapters = 7
	dxgiAdapterEnumOutputs  = 7
	dxgiOutputGetDesc       = 7
)

// dxgiOutputDesc is DXGI_OUTPUT_DESC.
type dxgiOutputDesc struct {
	DeviceName [32]uint16
	Desktop    RECT
	Attached   int32
	Rotation   uint32
	Monitor    uintptr
}

func init() {
	if unsafe.Sizeof(dxgiOutputDesc{}) != 96 {
		panic("win: DXGI_OUTPUT_DESC layout mismatch")
	}
}

// DXGIOutputOf finds a monitor among the graphics adapters' outputs: the
// adapter's number and the output's number on it, as FFmpeg counts them
// (d3d11va=…:ADAPTER and ddagrab=output_idx=OUTPUT).
func DXGIOutputOf(hmon uintptr) (adapter, output int, ok bool) {
	if hmon == 0 || pCreateDXGIFactory1.Find() != nil {
		return 0, 0, false
	}
	var factory uintptr
	if hr, _, _ := pCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); int32(hr) < 0 || factory == 0 {
		return 0, 0, false
	}
	defer comRelease(factory)
	for a := 0; a < 16; a++ {
		var ad uintptr
		if hr := comCall(factory, dxgiFactoryEnumAdapters, uintptr(a), uintptr(unsafe.Pointer(&ad))); int32(hr) < 0 || ad == 0 {
			break
		}
		for o := 0; o < 32; o++ {
			var out uintptr
			if hr := comCall(ad, dxgiAdapterEnumOutputs, uintptr(o), uintptr(unsafe.Pointer(&out))); int32(hr) < 0 || out == 0 {
				break
			}
			var d dxgiOutputDesc
			hr := comCall(out, dxgiOutputGetDesc, uintptr(unsafe.Pointer(&d)))
			comRelease(out)
			if int32(hr) >= 0 && d.Monitor == hmon {
				comRelease(ad)
				return a, o, true
			}
		}
		comRelease(ad)
	}
	return 0, 0, false
}
