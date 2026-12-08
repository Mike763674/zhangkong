//go:build windows

package win

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Virtual Display Driver (github.com/VirtualDrivers/Virtual-Display-Driver,
// MIT, signed by SignPath) reads its settings from this fixed folder.
const (
	VDDDir      = `C:\VirtualDisplayDriver`
	VDDHardware = `Root\MttVDD`
)

var guidDisplayClass = windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}

type spDevinfoData struct {
	cbSize    uint32
	ClassGuid windows.GUID
	DevInst   uint32
	Reserved  uintptr
}

const (
	dicdGenerateID      = 0x1
	spdrpHardwareID     = 0x1
	difRegisterDevice   = 0x19
	installflagForce    = 0x1
	digcfPresent        = 0x2
	crSuccess           = 0
	cmProbDisabled      = 22
	cmDisablePersist    = 0x8
	dnHasProblem        = 0x400
	invalidHandleValue  = ^uintptr(0)
	cmLocateDevnodeNorm = 0
)

// FindVDD returns the device instance ID of the installed virtual display
// adapter, or "" if it is not installed.
func FindVDD() (string, error) {
	h, _, e := pSetupDiGetClassDevsW.Call(uintptr(unsafe.Pointer(&guidDisplayClass)), 0, 0, 0)
	if h == invalidHandleValue {
		return "", lastErr(e)
	}
	defer pSetupDiDestroyDeviceInfoList.Call(h)
	for i := uint32(0); ; i++ {
		did := spDevinfoData{cbSize: uint32(unsafe.Sizeof(spDevinfoData{}))}
		r, _, _ := pSetupDiEnumDeviceInfo.Call(h, uintptr(i), uintptr(unsafe.Pointer(&did)))
		if r == 0 {
			return "", nil
		}
		buf := make([]uint16, 1024)
		var typ, need uint32
		r, _, _ = pSetupDiGetDeviceRegistryPropertyW.Call(h, uintptr(unsafe.Pointer(&did)), spdrpHardwareID,
			uintptr(unsafe.Pointer(&typ)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&need)))
		if r == 0 {
			continue
		}
		if !multiSzHas(buf, VDDHardware) {
			continue
		}
		id := make([]uint16, 512)
		r, _, e = pSetupDiGetDeviceInstanceIdW.Call(h, uintptr(unsafe.Pointer(&did)), uintptr(unsafe.Pointer(&id[0])), uintptr(len(id)), uintptr(unsafe.Pointer(&need)))
		if r == 0 {
			return "", lastErr(e)
		}
		return str16(id), nil
	}
}

func multiSzHas(buf []uint16, want string) bool {
	start := 0
	for i, c := range buf {
		if c == 0 {
			if i == start {
				return false
			}
			if strings.EqualFold(windows.UTF16ToString(buf[start:i]), want) {
				return true
			}
			start = i + 1
		}
	}
	return false
}

// InstallVDD copies the driver package from srcDir into VDDDir, writes the
// initial settings, creates the root-enumerated device and installs the
// driver on it (what "Add legacy hardware" does). The device is left
// disabled so no monitor appears until a session needs one.
func InstallVDD(srcDir string, settings []byte) (string, error) {
	if id, err := FindVDD(); err != nil {
		return "", err
	} else if id != "" {
		return id, nil
	}
	if err := os.MkdirAll(VDDDir, 0o755); err != nil {
		return "", err
	}
	for _, f := range []string{"MttVDD.inf", "MttVDD.dll", "MttVDD.cat"} {
		b, err := os.ReadFile(filepath.Join(srcDir, f))
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(VDDDir, f), b, 0o644); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(VDDDir, "vdd_settings.xml"), settings, 0o644); err != nil {
		return "", err
	}
	inf := filepath.Join(VDDDir, "MttVDD.inf")

	var guid windows.GUID
	className := make([]uint16, 256)
	r, _, e := pSetupDiGetINFClassW.Call(uintptr(unsafe.Pointer(utf16z(inf))), uintptr(unsafe.Pointer(&guid)), uintptr(unsafe.Pointer(&className[0])), 256, 0)
	if r == 0 {
		return "", fmt.Errorf("SetupDiGetINFClass: %w", lastErr(e))
	}
	h, _, e := pSetupDiCreateDeviceInfoList.Call(uintptr(unsafe.Pointer(&guid)), 0)
	if h == invalidHandleValue {
		return "", fmt.Errorf("SetupDiCreateDeviceInfoList: %w", lastErr(e))
	}
	defer pSetupDiDestroyDeviceInfoList.Call(h)
	did := spDevinfoData{cbSize: uint32(unsafe.Sizeof(spDevinfoData{}))}
	r, _, e = pSetupDiCreateDeviceInfoW.Call(h, uintptr(unsafe.Pointer(&className[0])), uintptr(unsafe.Pointer(&guid)), 0, 0, dicdGenerateID, uintptr(unsafe.Pointer(&did)))
	if r == 0 {
		return "", fmt.Errorf("SetupDiCreateDeviceInfo: %w", lastErr(e))
	}
	hwid, _ := windows.UTF16FromString(VDDHardware)
	hwid = append(hwid, 0) // multi-sz: double terminator
	r, _, e = pSetupDiSetDeviceRegistryPropertyW.Call(h, uintptr(unsafe.Pointer(&did)), spdrpHardwareID, uintptr(unsafe.Pointer(&hwid[0])), uintptr(len(hwid)*2))
	if r == 0 {
		return "", fmt.Errorf("set hardware id: %w", lastErr(e))
	}
	r, _, e = pSetupDiCallClassInstaller.Call(difRegisterDevice, h, uintptr(unsafe.Pointer(&did)))
	if r == 0 {
		return "", fmt.Errorf("register device: %w", lastErr(e))
	}
	var reboot int32
	r, _, e = pUpdateDriverForPlugAndPlayDevicesW.Call(0, uintptr(unsafe.Pointer(utf16z(VDDHardware))), uintptr(unsafe.Pointer(utf16z(inf))), installflagForce, uintptr(unsafe.Pointer(&reboot)))
	if r == 0 {
		pSetupDiRemoveDevice.Call(h, uintptr(unsafe.Pointer(&did)))
		return "", fmt.Errorf("install driver: %w", lastErr(e))
	}
	id, err := FindVDD()
	if err != nil || id == "" {
		return "", errors.New("driver installed but device not found")
	}
	return id, SetDeviceEnabled(id, false)
}

func locate(instanceID string) (uint32, error) {
	var dn uint32
	r, _, _ := pCMLocateDevNodeW.Call(uintptr(unsafe.Pointer(&dn)), uintptr(unsafe.Pointer(utf16z(instanceID))), cmLocateDevnodeNorm)
	if r != crSuccess {
		return 0, fmt.Errorf("CM_Locate_DevNode(%s): 0x%x", instanceID, r)
	}
	return dn, nil
}

// DeviceEnabled reports whether the device is running (not disabled).
func DeviceEnabled(instanceID string) (bool, error) {
	dn, err := locate(instanceID)
	if err != nil {
		return false, err
	}
	var status, problem uint32
	r, _, _ := pCMGetDevNodeStatus.Call(uintptr(unsafe.Pointer(&status)), uintptr(unsafe.Pointer(&problem)), uintptr(dn), 0)
	if r != crSuccess {
		return false, fmt.Errorf("CM_Get_DevNode_Status: 0x%x", r)
	}
	return !(status&dnHasProblem != 0 && problem == cmProbDisabled), nil
}

// SetDeviceEnabled enables or disables the device (persistently).
func SetDeviceEnabled(instanceID string, enable bool) error {
	dn, err := locate(instanceID)
	if err != nil {
		return err
	}
	var r uintptr
	if enable {
		r, _, _ = pCMEnableDevNode.Call(uintptr(dn), 0)
	} else {
		r, _, _ = pCMDisableDevNode.Call(uintptr(dn), cmDisablePersist)
	}
	if r != crSuccess {
		return fmt.Errorf("CM_%s_DevNode: 0x%x", map[bool]string{true: "Enable", false: "Disable"}[enable], r)
	}
	return nil
}

var pWaitNamedPipeW = kernel32.NewProc("WaitNamedPipeW")

// pipeWait is how long the first request of a reload waits for the driver's
// pipe (see askPipe). The driver serves its pipe one instance at a time: it
// makes one, takes a request on it, handles it, and closes it before it
// makes the next (Driver.cpp of Virtual Display Driver 26.12.3:
// NamedPipeServer, HandleClient). So the pipe is busy (ERROR_PIPE_BUSY)
// while the driver is on a request, and gone (ERROR_FILE_NOT_FOUND) until it
// has made the next: where a request has the driver started again, only once
// it is back (see askPipe).
const pipeWait = 2 * time.Second

// ReloadVDD sends the running driver RELOAD_DRIVER through its control pipe
// (its device is not disabled and enabled here). Where the pipe does not
// take the request at once (the driver is on another request, has not made
// its pipe again since one, or serves none), it waits for the pipe up to
// wait (0: not at all). An error means the request did not get to the
// driver. It returns once the request is written: the driver handles it
// after that, and the monitor with the new settings comes later still (see
// askPipe).
func ReloadVDD(wait time.Duration) error {
	name := utf16z(`\\.\pipe\MTTVirtualDisplayPipe`)
	deadline := time.Now().Add(wait)
	var h windows.Handle
	for {
		var err error
		h, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err == nil {
			break
		}
		busy := errors.Is(err, windows.ERROR_PIPE_BUSY)
		left := time.Until(deadline)
		if left <= 0 || !busy && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return fmt.Errorf("driver pipe: %w", err)
		}
		if busy {
			// Returns when the pipe is free (or gone, or the time is up).
			if r, _, _ := pWaitNamedPipeW.Call(uintptr(unsafe.Pointer(name)), uintptr(left.Milliseconds()+1)); r != 0 {
				continue
			}
		}
		time.Sleep(min(100*time.Millisecond, left))
	}
	defer windows.CloseHandle(h)
	msg, _ := windows.UTF16FromString("RELOAD_DRIVER")
	b := unsafe.Slice((*byte)(unsafe.Pointer(&msg[0])), len(msg)*2)
	var n uint32
	if err := windows.WriteFile(h, b, &n, nil); err != nil {
		return fmt.Errorf("driver pipe write: %w", err)
	}
	return nil
}

// RestartDevice disables and re-enables a device, retrying while Windows
// vetoes the removal.
func RestartDevice(instanceID string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = SetDeviceEnabled(instanceID, false); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	return SetDeviceEnabled(instanceID, true)
}

// VDDSettings renders the driver's settings file: one monitor offering
// exactly the given modes at 60 Hz and, where rate says more for a mode, at
// that refresh rate as well (nil: 60 Hz alone), rendered on the named GPU.
// Each mode is written once, with the higher rate as its own; 60 Hz is the
// file's global rate, which the driver adds to every mode, so the driver
// has as many modes to offer as with 60 alone. (Three global rates, 60, 90
// and 120, were tried on 2026-12-06: the driver did not come back with the
// modes at all.)
func VDDSettings(gpu string, modes [][2]int, rate func([2]int) int) []byte {
	var b strings.Builder
	b.WriteString("<?xml version='1.0' encoding='utf-8'?>\n<vdd_settings>\n")
	b.WriteString("  <monitors><count>1</count></monitors>\n")
	fmt.Fprintf(&b, "  <gpu><friendlyname>%s</friendlyname></gpu>\n", xmlEscape(gpu))
	b.WriteString("  <global><g_refresh_rate>60</g_refresh_rate></global>\n  <resolutions>\n")
	for _, m := range modes {
		hz := 60
		if rate != nil {
			hz = max(rate(m), 60)
		}
		fmt.Fprintf(&b, "    <resolution><width>%d</width><height>%d</height><refresh_rate>%d</refresh_rate></resolution>\n", m[0], m[1], hz)
	}
	b.WriteString(`  </resolutions>
  <logging><SendLogsThroughPipe>false</SendLogsThroughPipe><logging>false</logging><debuglogging>false</debuglogging></logging>
  <colour><SDR10bit>false</SDR10bit><HDRPlus>false</HDRPlus><ColourFormat>RGB</ColourFormat></colour>
  <cursor><HardwareCursor>true</HardwareCursor><CursorMaxX>128</CursorMaxX><CursorMaxY>128</CursorMaxY><AlphaCursorSupport>true</AlphaCursorSupport><XorCursorSupportLevel>2</XorCursorSupportLevel></cursor>
  <edid><CustomEdid>false</CustomEdid><CustomDisplayId>false</CustomDisplayId><PreventSpoof>false</PreventSpoof><EdidCeaOverride>false</EdidCeaOverride></edid>
  <iddcx><D3D12SwapChain>true</D3D12SwapChain><VirtualI2c>false</VirtualI2c><StaticDesktopReencodeFrameCount>0</StaticDesktopReencodeFrameCount></iddcx>
  <edid_integration><enabled>false</enabled><auto_configure_from_edid>false</auto_configure_from_edid><edid_profile_path>EDID/monitor_profile.xml</edid_profile_path><override_manual_settings>false</override_manual_settings><fallback_on_error>true</fallback_on_error></edid_integration>
  <auto_resolutions><enabled>false</enabled><source_priority>manual</source_priority></auto_resolutions>
  <color_advanced><bit_depth_management><auto_select_from_color_space>false</auto_select_from_color_space><force_bit_depth>8</force_bit_depth><fp16_surface_support>true</fp16_surface_support></bit_depth_management><color_format_extended><sdr_white_level>80.0</sdr_white_level></color_format_extended></color_advanced>
</vdd_settings>
`)
	return []byte(b.String())
}

// WriteVDDSettings replaces the driver's settings file (in place: the file
// keeps the permissions the driver reads it with).
func WriteVDDSettings(xml []byte) error {
	return os.WriteFile(filepath.Join(VDDDir, "vdd_settings.xml"), xml, 0o644)
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
