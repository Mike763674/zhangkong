//go:build windows

package win

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

type displayDevice struct {
	cb           uint32
	DeviceName   [32]uint16
	DeviceString [128]uint16
	StateFlags   uint32
	DeviceID     [128]uint16
	DeviceKey    [128]uint16
}

type devMode struct {
	DeviceName         [32]uint16
	SpecVersion        uint16
	DriverVersion      uint16
	Size               uint16
	DriverExtra        uint16
	Fields             uint32
	PositionX          int32
	PositionY          int32
	DisplayOrientation uint32
	DisplayFixedOutput uint32
	Color              int16
	Duplex             int16
	YResolution        int16
	TTOption           int16
	Collate            int16
	FormName           [32]uint16
	LogPixels          uint16
	BitsPerPel         uint32
	PelsWidth          uint32
	PelsHeight         uint32
	DisplayFlags       uint32
	DisplayFrequency   uint32
	ICMMethod          uint32
	ICMIntent          uint32
	MediaType          uint32
	DitherType         uint32
	Reserved1          uint32
	Reserved2          uint32
	PanningWidth       uint32
	PanningHeight      uint32
}

type monitorInfoEx struct {
	cbSize    uint32
	RcMonitor RECT
	RcWork    RECT
	DwFlags   uint32
	SzDevice  [32]uint16
}

const (
	displayDeviceAttachedToDesktop = 0x1
	displayDevicePrimary           = 0x4

	dmPosition         = 0x20
	dmPelsWidth        = 0x80000
	dmPelsHeight       = 0x100000
	dmDisplayFrequency = 0x400000

	cdsUpdateRegistry = 0x1
	cdsNoReset        = 0x10000000

	enumCurrentSettings = ^uintptr(0) // (DWORD)-1
)

func init() {
	if unsafe.Sizeof(devMode{}) != 220 || unsafe.Sizeof(displayDevice{}) != 840 || unsafe.Sizeof(monitorInfoEx{}) != 104 {
		panic("win: struct layout mismatch")
	}
}

// Display describes one display output known to Windows.
type Display struct {
	Name     string // \\.\DISPLAYn
	Adapter  string // adapter description
	DeviceID string
	Attached bool
	Primary  bool
}

// Displays lists all display outputs.
func Displays() []Display {
	var out []Display
	for i := uint32(0); ; i++ {
		dd := displayDevice{cb: uint32(unsafe.Sizeof(displayDevice{}))}
		r, _, _ := pEnumDisplayDevicesW.Call(0, uintptr(i), uintptr(unsafe.Pointer(&dd)), 0)
		if r == 0 {
			return out
		}
		out = append(out, Display{
			Name:     str16(dd.DeviceName[:]),
			Adapter:  str16(dd.DeviceString[:]),
			DeviceID: str16(dd.DeviceID[:]),
			Attached: dd.StateFlags&displayDeviceAttachedToDesktop != 0,
			Primary:  dd.StateFlags&displayDevicePrimary != 0,
		})
	}
}

// FindVirtualDisplay returns the output that belongs to the virtual display
// driver, or "" if it is not present.
func FindVirtualDisplay() string {
	for _, d := range Displays() {
		if strings.Contains(strings.ToLower(d.DeviceID), "mttvdd") {
			return d.Name
		}
	}
	return ""
}

// PrimaryRect returns the bounds of the primary monitor.
func PrimaryRect() RECT {
	for _, m := range Monitors() {
		if m.Primary {
			return m.Rect
		}
	}
	return RECT{0, 0, 1920, 1080}
}

// Monitor is an active monitor on the desktop.
type Monitor struct {
	Handle  uintptr
	Device  string
	Rect    RECT
	Work    RECT
	Primary bool
}

// A Windows callback made from a Go function takes one of the Go runtime's
// 2000 callback slots for good, and a new function value takes a new slot:
// a callback made on every call ends the process ("too many callback
// functions") once the host has run long enough. So each enumeration has one
// callback, made once; it collects into a variable its lock guards.
var (
	monEnumMu sync.Mutex
	monEnumTo []Monitor
	monEnumCB = sync.OnceValue(func() uintptr {
		return syscall.NewCallback(func(hmon, hdc, rect, lparam uintptr) uintptr {
			mi := monitorInfoEx{cbSize: uint32(unsafe.Sizeof(monitorInfoEx{}))}
			r, _, _ := pGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi)))
			if r != 0 {
				monEnumTo = append(monEnumTo, Monitor{Handle: hmon, Device: str16(mi.SzDevice[:]), Rect: mi.RcMonitor, Work: mi.RcWork, Primary: mi.DwFlags&1 != 0})
			}
			return 1
		})
	})
)

// Monitors lists the monitors attached to the desktop.
func Monitors() []Monitor {
	monEnumMu.Lock()
	defer monEnumMu.Unlock()
	monEnumTo = nil
	pEnumDisplayMonitors.Call(0, 0, monEnumCB(), 0)
	out := monEnumTo
	monEnumTo = nil
	return out
}

// MonitorOf returns the monitor showing the given output.
func MonitorOf(device string) (Monitor, bool) {
	for _, m := range Monitors() {
		if strings.EqualFold(m.Device, device) {
			return m, true
		}
	}
	return Monitor{}, false
}

// CurrentMode returns the active resolution and position of an output.
func CurrentMode(device string) (w, h, x, y int, ok bool) {
	dm := devMode{Size: uint16(unsafe.Sizeof(devMode{}))}
	r, _, _ := pEnumDisplaySettingsW.Call(uintptr(unsafe.Pointer(utf16z(device))), enumCurrentSettings, uintptr(unsafe.Pointer(&dm)))
	if r == 0 {
		return 0, 0, 0, 0, false
	}
	return int(dm.PelsWidth), int(dm.PelsHeight), int(dm.PositionX), int(dm.PositionY), true
}

// ModeAvailable reports whether an output offers a resolution.
func ModeAvailable(device string, w, h int) bool { return ModeAvailableAt(device, w, h, 0) }

// ModeAvailableAt reports whether an output offers a resolution at a
// refresh rate (0: at any).
func ModeAvailableAt(device string, w, h, hz int) bool {
	for i := uintptr(0); i < 8192; i++ {
		dm := devMode{Size: uint16(unsafe.Sizeof(devMode{}))}
		r, _, _ := pEnumDisplaySettingsW.Call(uintptr(unsafe.Pointer(utf16z(device))), i, uintptr(unsafe.Pointer(&dm)))
		if r == 0 {
			return false
		}
		if int(dm.PelsWidth) == w && int(dm.PelsHeight) == h && (hz == 0 || int(dm.DisplayFrequency) == hz) {
			return true
		}
	}
	return false
}

// CurrentRate is an output's refresh rate now (0: not known).
func CurrentRate(device string) int {
	dm := devMode{Size: uint16(unsafe.Sizeof(devMode{}))}
	r, _, _ := pEnumDisplaySettingsW.Call(uintptr(unsafe.Pointer(utf16z(device))), enumCurrentSettings, uintptr(unsafe.Pointer(&dm)))
	if r == 0 {
		return 0
	}
	return int(dm.DisplayFrequency)
}

// SetMode sets an output's resolution, refresh rate (0: 60 Hz) and desktop
// position, attaching it to the desktop if it was not, and applies the
// change.
func SetMode(device string, w, h, x, y, hz int) error {
	if hz <= 0 {
		hz = 60
	}
	dm := devMode{
		Size:             uint16(unsafe.Sizeof(devMode{})),
		Fields:           dmPelsWidth | dmPelsHeight | dmDisplayFrequency | dmPosition,
		PelsWidth:        uint32(w),
		PelsHeight:       uint32(h),
		DisplayFrequency: uint32(hz),
		PositionX:        int32(x),
		PositionY:        int32(y),
	}
	r, _, _ := pChangeDisplaySettingsExW.Call(uintptr(unsafe.Pointer(utf16z(device))), uintptr(unsafe.Pointer(&dm)), 0, cdsUpdateRegistry|cdsNoReset, 0)
	if int32(r) != 0 {
		return fmt.Errorf("ChangeDisplaySettingsEx(%s %dx%d): %d", device, w, h, int32(r))
	}
	r, _, _ = pChangeDisplaySettingsExW.Call(0, 0, 0, 0, 0)
	if int32(r) != 0 {
		return fmt.Errorf("apply display settings: %d", int32(r))
	}
	return nil
}

// MakePrimary attaches an output at (0,0) as the primary display with the
// given mode (hz 0: whatever refresh rate Windows picks) and detaches the
// listed outputs, in one change.
func MakePrimary(device string, w, h, hz int, detach ...string) error {
	const cdsSetPrimary = 0x10
	dm := devMode{Size: uint16(unsafe.Sizeof(devMode{})), Fields: dmPelsWidth | dmPelsHeight | dmPosition, PelsWidth: uint32(w), PelsHeight: uint32(h)}
	if hz > 0 {
		dm.Fields |= dmDisplayFrequency
		dm.DisplayFrequency = uint32(hz)
	}
	r, _, _ := pChangeDisplaySettingsExW.Call(uintptr(unsafe.Pointer(utf16z(device))), uintptr(unsafe.Pointer(&dm)), 0, cdsUpdateRegistry|cdsNoReset|cdsSetPrimary, 0)
	if int32(r) != 0 {
		return fmt.Errorf("set primary %s: %d", device, int32(r))
	}
	for _, d := range detach {
		off := devMode{Size: uint16(unsafe.Sizeof(devMode{})), Fields: dmPelsWidth | dmPelsHeight | dmPosition}
		if r, _, _ := pChangeDisplaySettingsExW.Call(uintptr(unsafe.Pointer(utf16z(d))), uintptr(unsafe.Pointer(&off)), 0, cdsUpdateRegistry|cdsNoReset, 0); int32(r) != 0 {
			return fmt.Errorf("detach %s: %d", d, int32(r))
		}
	}
	r, _, _ = pChangeDisplaySettingsExW.Call(0, 0, 0, 0, 0)
	if int32(r) != 0 {
		return fmt.Errorf("apply display settings: %d", int32(r))
	}
	return nil
}

type targetDeviceName struct {
	Header           deviceInfoHeader
	Flags            uint32
	OutputTechnology uint32
	EdidManufacture  uint16
	EdidProduct      uint16
	ConnectorInst    uint32
	FriendlyName     [64]uint16
	DevicePath       [128]uint16
}

const (
	qdcAllPaths        = 0x1
	qdcOnlyActivePaths = 0x2
)

// queryConfig reads the display paths and modes Windows has (flags: which
// paths), reading again when their number changed between asking for it and
// reading them (a monitor came or went).
func queryConfig(flags uintptr) ([]pathInfo, []modeInfo, error) {
	const errorInsufficientBuffer = 122
	for try := 1; ; try++ {
		var np, nm uint32
		if r, _, _ := pGetDisplayConfigBufferSizes.Call(flags, uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&nm))); r != 0 {
			return nil, nil, fmt.Errorf("GetDisplayConfigBufferSizes: %d", r)
		}
		paths := make([]pathInfo, np+1)
		modes := make([]modeInfo, nm+1)
		r, _, _ := pQueryDisplayConfig.Call(flags, uintptr(unsafe.Pointer(&np)), uintptr(unsafe.Pointer(&paths[0])), uintptr(unsafe.Pointer(&nm)), uintptr(unsafe.Pointer(&modes[0])), 0)
		if r == errorInsufficientBuffer && try < 5 {
			continue
		}
		if r != 0 {
			return nil, nil, fmt.Errorf("QueryDisplayConfig: %d", r)
		}
		return paths[:np], modes[:nm], nil
	}
}

// othersLast is what Windows last said about other monitors.
var othersLast atomic.Bool

// OtherDisplays reports whether any monitor other than the virtual display
// is connected (attached to the desktop or not). When Windows does not say
// this time, it returns the error with what Windows said last (false before
// it ever did), for callers that would rather leave something alone then.
// Windows does not say, for one, to a process without access to the
// console's desktop.
func OtherDisplays() (bool, error) {
	paths, _, err := queryConfig(qdcAllPaths)
	if err != nil {
		return othersLast.Load(), err
	}
	others := false
	for _, p := range paths {
		if p.Target.TargetAvailable == 0 {
			continue
		}
		tn := targetDeviceName{Header: deviceInfoHeader{Type: 2, Size: uint32(unsafe.Sizeof(targetDeviceName{})), AdapterID: p.Target.AdapterID, ID: p.Target.ID}}
		if r, _, _ := pDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&tn))); r != 0 {
			continue
		}
		name, path := str16(tn.FriendlyName[:]), strings.ToUpper(str16(tn.DevicePath[:]))
		if strings.Contains(name, "VDD by MTT") || strings.Contains(path, "MTT1337") {
			continue
		}
		others = true
		break
	}
	othersLast.Store(others)
	return others, nil
}

// ExtendAll attaches every connected monitor (Windows' "Extend").
func ExtendAll() error {
	const sdcTopologyExtend = 0x4
	if r, _, _ := pSetDisplayConfig.Call(0, 0, 0, 0, sdcApply|sdcTopologyExtend); r != 0 {
		return fmt.Errorf("SetDisplayConfig(extend): %d", r)
	}
	return nil
}

// IsAttached reports whether an output is part of the desktop.
func IsAttached(device string) bool {
	for _, d := range Displays() {
		if strings.EqualFold(d.Name, device) {
			return d.Attached
		}
	}
	return false
}

// Detach removes an output from the desktop without unplugging it.
func Detach(device string) error {
	dm := devMode{Size: uint16(unsafe.Sizeof(devMode{})), Fields: dmPelsWidth | dmPelsHeight | dmPosition}
	r, _, _ := pChangeDisplaySettingsExW.Call(uintptr(unsafe.Pointer(utf16z(device))), uintptr(unsafe.Pointer(&dm)), 0, cdsUpdateRegistry|cdsNoReset, 0)
	if int32(r) != 0 {
		return fmt.Errorf("detach %s: %d", device, int32(r))
	}
	r, _, _ = pChangeDisplaySettingsExW.Call(0, 0, 0, 0, 0)
	if int32(r) != 0 {
		return fmt.Errorf("apply display settings: %d", int32(r))
	}
	return nil
}

// DisplaySnapshot is the active display layout, to be put back after the
// virtual display's driver reloads (which makes Windows re-arrange monitors).
type DisplaySnapshot struct {
	paths []pathInfo
	modes []modeInfo
}

const (
	sdcTopologySupplied         = 0x10
	sdcUseDatabaseCurrent       = 0x0F
	sdcUseSuppliedDisplayConfig = 0x20
	sdcApply                    = 0x80
	sdcSaveToDatabase           = 0x200
	sdcAllowChanges             = 0x400
)

// SnapshotDisplays records the active layout.
func SnapshotDisplays() (*DisplaySnapshot, error) {
	paths, modes, err := queryConfig(qdcOnlyActivePaths)
	if err != nil {
		return nil, err
	}
	return &DisplaySnapshot{paths: paths, modes: modes}, nil
}

// Apply restores the recorded layout; if one of its monitors is gone it falls
// back to the layout Windows remembers for the monitors now connected.
func (s *DisplaySnapshot) Apply() error {
	if s != nil && len(s.paths) > 0 {
		r, _, _ := pSetDisplayConfig.Call(uintptr(len(s.paths)), uintptr(unsafe.Pointer(&s.paths[0])),
			uintptr(len(s.modes)), uintptr(unsafe.Pointer(&s.modes[0])),
			sdcApply|sdcUseSuppliedDisplayConfig|sdcAllowChanges|sdcSaveToDatabase)
		if r == 0 {
			return nil
		}
	}
	r, _, _ := pSetDisplayConfig.Call(0, 0, 0, 0, sdcApply|sdcUseDatabaseCurrent)
	if r != 0 {
		return fmt.Errorf("SetDisplayConfig: %d", r)
	}
	return nil
}

// --- DPI scaling through the (undocumented but stable) DisplayConfig types
// used by Windows Settings: -3 gets and -4 sets the scale of a source,
// expressed in steps relative to the recommended scale.

type luid struct {
	Low  uint32
	High int32
}

type pathSourceInfo struct {
	AdapterID   luid
	ID          uint32
	ModeInfoIdx uint32
	StatusFlags uint32
}

type pathTargetInfo struct {
	AdapterID        luid
	ID               uint32
	ModeInfoIdx      uint32
	OutputTechnology uint32
	Rotation         uint32
	Scaling          uint32
	RefreshNum       uint32
	RefreshDen       uint32
	ScanLineOrdering uint32
	TargetAvailable  int32
	StatusFlags      uint32
}

type pathInfo struct {
	Source pathSourceInfo
	Target pathTargetInfo
	Flags  uint32
}

type modeInfo struct {
	InfoType  uint32
	ID        uint32
	AdapterID luid
	Union     [48]byte
}

type deviceInfoHeader struct {
	Type      int32
	Size      uint32
	AdapterID luid
	ID        uint32
}

type sourceDeviceName struct {
	Header        deviceInfoHeader
	GDIDeviceName [32]uint16
}

type dpiGet struct {
	Header        deviceInfoHeader
	Min, Cur, Max int32
}

type dpiSet struct {
	Header   deviceInfoHeader
	ScaleRel int32
}

var dpiSteps = []int{100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500}

func sourceOf(device string) (luid, uint32, error) {
	paths, _, err := queryConfig(qdcOnlyActivePaths)
	if err != nil {
		return luid{}, 0, err
	}
	for _, p := range paths {
		sn := sourceDeviceName{Header: deviceInfoHeader{Type: 1, Size: uint32(unsafe.Sizeof(sourceDeviceName{})), AdapterID: p.Source.AdapterID, ID: p.Source.ID}}
		if r, _, _ := pDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&sn))); r == 0 {
			if strings.EqualFold(str16(sn.GDIDeviceName[:]), device) {
				return p.Source.AdapterID, p.Source.ID, nil
			}
		}
	}
	return luid{}, 0, fmt.Errorf("no active path for %s", device)
}

// ScaleOf reports an output's display scaling in percent (100 if unknown).
func ScaleOf(device string) int {
	adapter, id, err := sourceOf(device)
	if err != nil {
		return 100
	}
	g := dpiGet{Header: deviceInfoHeader{Type: -3, Size: uint32(unsafe.Sizeof(dpiGet{})), AdapterID: adapter, ID: id}}
	if r, _, _ := pDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&g))); r != 0 {
		return 100
	}
	if idx := int(-g.Min) + int(g.Cur); idx >= 0 && idx < len(dpiSteps) {
		return dpiSteps[idx]
	}
	return 100
}

// SetScale sets an output's display scaling in percent (100, 125, … 500),
// clamped to what Windows allows for that output.
func SetScale(device string, percent int) (int, error) {
	applied, _, err := setScale(device, percent)
	return applied, err
}

// setScale is SetScale, saying as well whether the scaling changed: when it
// is what was asked for already, it is not set again.
func setScale(device string, percent int) (int, bool, error) {
	adapter, id, err := sourceOf(device)
	if err != nil {
		return 0, false, err
	}
	g := dpiGet{Header: deviceInfoHeader{Type: -3, Size: uint32(unsafe.Sizeof(dpiGet{})), AdapterID: adapter, ID: id}}
	if r, _, _ := pDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&g))); r != 0 {
		return 0, false, fmt.Errorf("get dpi: %d", r)
	}
	rel, applied := scaleStep(percent, g.Min, g.Max)
	if rel == g.Cur {
		return applied, false, nil
	}
	s := dpiSet{Header: deviceInfoHeader{Type: -4, Size: uint32(unsafe.Sizeof(dpiSet{})), AdapterID: adapter, ID: id}, ScaleRel: rel}
	if r, _, _ := pDisplayConfigSetDeviceInfo.Call(uintptr(unsafe.Pointer(&s))); r != 0 {
		return 0, false, fmt.Errorf("set dpi: %d", r)
	}
	return applied, true, nil
}

// scaleStep is the step for percent relative to the scaling Windows
// recommends, within the steps it allows (lo, the lowest, is minus the
// recommended one's place in dpiSteps), and the percent that step is.
func scaleStep(percent int, lo, hi int32) (int32, int) {
	recommended := int(-lo)
	target := 0
	for i, s := range dpiSteps {
		if s <= percent {
			target = i
		}
	}
	rel := min(max(int32(target-recommended), lo), hi)
	idx := recommended + int(rel)
	if idx < 0 || idx >= len(dpiSteps) {
		return rel, percent
	}
	return rel, dpiSteps[idx]
}
